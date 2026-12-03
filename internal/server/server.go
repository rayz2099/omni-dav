package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"omni-dav/internal/config"
)

// Option 定义 Server 构造时的可选扩展配置，用于在不破坏既有调用方的前提下注入运行期依赖。
type Option func(*Server)

// WithStatusProvider 注入实时同步进度快照函数，供 GET /status 端点动态返回同步状态。
func WithStatusProvider(fn func() any) Option {
	return func(s *Server) {
		s.statusFn = fn
	}
}

// Server 封装 omni-dav 的 HTTP 网关，统一承载 /healthz 健康检查与受 BasicAuth 保护的 WebDAV、/status 路由。
type Server struct {
	cfg      *config.Config
	handler  http.Handler
	httpSrv  *http.Server
	log      *slog.Logger
	statusFn func() any
}

// New 构造 HTTP 服务实例，按配置挂载健康检查、实时进度查询与 WebDAV 处理器。
func New(cfg *config.Config, davHandler http.Handler, log *slog.Logger, opts ...Option) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("server: config is required")
	}
	if davHandler == nil {
		return nil, errors.New("server: webdav handler is required")
	}
	if log == nil {
		log = slog.Default()
	}

	srv := &Server{
		cfg: cfg,
		log: log,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(srv)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		tenants := cfg.TenantNames()
		if tenants == nil {
			tenants = []string{}
		}
		payload := struct {
			Status   string   `json:"status"`
			Hostname string   `json:"hostname"`
			Tenants  []string `json:"tenants"`
		}{
			Status:   "ok",
			Hostname: cfg.EffectiveHostname(),
			Tenants:  tenants,
		}
		_ = json.NewEncoder(w).Encode(payload)
	})

	statusHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.handleStatus(w, r)
	})
	statusAuth := wrapBasicAuth(statusHandler, cfg.Server.Username, cfg.Server.Password, log)
	mux.Handle("/status", statusAuth)

	protected := wrapBasicAuth(davHandler, cfg.Server.Username, cfg.Server.Password, log)
	prefix := strings.TrimRight(cfg.Server.DavPrefix, "/")
	if prefix == "" {
		mux.Handle("/", protected)
	} else {
		// 同时注册无尾斜杠与带尾斜杠前缀，避免 PROPFIND /dav 被 ServeMux 301 重定向破坏客户端握手。
		mux.Handle(prefix, protected)
		mux.Handle(prefix+"/", protected)
	}

	httpSrv := &http.Server{
		Addr:    cfg.Server.Listen,
		Handler: mux,
		// 仅限制请求头读取超时；读写总超时留空以免大文件流式传输被服务端提前掐断。
		ReadHeaderTimeout: 30 * time.Second,
	}

	srv.handler = mux
	srv.httpSrv = httpSrv
	return srv, nil
}

// handleStatus 以只读 JSON 形式输出同步器实时进度；未注入数据源时显式返回 503。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.statusFn == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"error":"status provider not configured"}` + "\n"))
		}
		return
	}
	report := s.statusFn()
	if report == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"error":"status report unavailable"}` + "\n"))
		}
		return
	}

	// 先序列化进内存缓冲再写状态码，避免编码报错时向客户端返回半截 200 响应。
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(report); err != nil {
		s.log.Error("encode /status response failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(buf.Bytes())
}

// Handler 返回内部组合后的 HTTP 处理器，便于单元测试直接挂载 httptest。
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ListenAndServe 启动 HTTP 监听并阻塞至 ctx 取消，随后执行带超时上限的优雅停机。
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Server.Listen)
	if err != nil {
		s.log.Error("http listen failed", "addr", s.cfg.Server.Listen, "err", err)
		return fmt.Errorf("server: listen %s: %w", s.cfg.Server.Listen, err)
	}
	s.log.Info("webdav server listening",
		"addr", ln.Addr().String(),
		"prefix", s.cfg.Server.DavPrefix,
		"auth", s.cfg.Server.Username != "",
		"tenants", s.cfg.TenantNames(),
	)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := s.httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if shutErr := s.httpSrv.Shutdown(shutCtx); shutErr != nil {
			s.log.Error("http server shutdown failed", "err", shutErr)
			return fmt.Errorf("server: shutdown: %w", shutErr)
		}
		return <-errCh
	}
}

func wrapBasicAuth(next http.Handler, username, password string, log *slog.Logger) http.Handler {
	if username == "" {
		return next
	}
	wantUser := []byte(username)
	wantPass := []byte(password)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		// 使用恒定时间比较校验凭据，避免按位短路比较暴露账号或口令长度特征。
		userMatch := subtle.ConstantTimeCompare([]byte(u), wantUser)
		passMatch := subtle.ConstantTimeCompare([]byte(p), wantPass)
		if !ok || (userMatch&passMatch) != 1 {
			log.Warn("webdav unauthorized request", "remote", r.RemoteAddr, "method", r.Method, "path", r.URL.Path)
			w.Header().Set("WWW-Authenticate", `Basic realm="omni-dav"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
