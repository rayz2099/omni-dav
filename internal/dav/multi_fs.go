package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
)

// MultiOption 用于定制 MultiFS 的只读保护与 macOS 元数据探测过滤等全局策略。
type MultiOption func(*MultiFS)

// WithMultiReadOnly 设置多租户 WebDAV 根文件系统的全局只读模式。
func WithMultiReadOnly(ro bool) MultiOption {
	return func(m *MultiFS) {
		m.readOnly = ro
	}
}

// WithMultiIgnoreAppleJunk 控制是否在多租户路由层提前拦截 Finder 元数据探测文件。
func WithMultiIgnoreAppleJunk(ignore bool) MultiOption {
	return func(m *MultiFS) {
		m.ignoreAppleJunk = ignore
	}
}

// MultiFS 将多个租户的 *FS 聚合为单一 webdav.FileSystem，在根路径下按 /<tenant>/... 提供强隔离路由。
// 根路径 / 仅作为只读虚拟目录列举租户列表，防止客户端误写入或跨租户移动破坏账号边界。
type MultiFS struct {
	tenants         map[string]*FS
	names           []string
	bootTime        time.Time
	readOnly        bool
	ignoreAppleJunk bool
	log             *slog.Logger
}

// NewMultiFS 构造多租户 WebDAV 文件系统；要求至少包含一个合法租户且映射键与租户实例一致。
func NewMultiFS(tenants map[string]*FS, log *slog.Logger, opts ...MultiOption) (*MultiFS, error) {
	if len(tenants) == 0 {
		return nil, errors.New("dav: at least one tenant fs is required")
	}
	if log == nil {
		log = slog.Default()
	}

	copied := make(map[string]*FS, len(tenants))
	names := make([]string, 0, len(tenants))
	for name, tfs := range tenants {
		if err := config.ValidateTenantName(name); err != nil {
			return nil, fmt.Errorf("dav: invalid tenant %q: %w", name, err)
		}
		if tfs == nil {
			return nil, fmt.Errorf("dav: tenant %q fs is nil", name)
		}
		if tfs.tenant != "" && tfs.tenant != name {
			return nil, fmt.Errorf("dav: tenant key %q mismatches fs tenant %q", name, tfs.tenant)
		}
		copied[name] = tfs
		names = append(names, name)
	}
	sort.Strings(names)

	m := &MultiFS{
		tenants:         copied,
		names:           names,
		bootTime:        time.Now().UTC(),
		ignoreAppleJunk: true,
		log:             log,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// TenantNames 返回按字典序排列的全部已挂载租户名称副本。
func (m *MultiFS) TenantNames() []string {
	if m == nil {
		return nil
	}
	out := make([]string, len(m.names))
	copy(out, m.names)
	return out
}

// TenantFS 返回指定租户对应的底层 *FS，未找到时返回 false。
func (m *MultiFS) TenantFS(tenant string) (*FS, bool) {
	if m == nil {
		return nil, false
	}
	tfs, ok := m.tenants[tenant]
	return tfs, ok
}

// InvalidateCache 仅失效指定租户的目录列表与元信息缓存，避免单租户写入影响其他租户缓存命中率。
func (m *MultiFS) InvalidateCache(tenant, remotePath string) {
	if m == nil {
		return
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return
	}
	tfs.InvalidateCache(remotePath)
}

// Mkdir 将目录创建路由至对应租户；禁止在根路径 / 或租户根 /<tenant> 上执行写操作。
func (m *MultiFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if m.readOnly || (m.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot || sub == "/" {
		m.log.Warn("refusing mkdir on multi-tenant root or tenant root", "path", name)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return os.ErrNotExist
	}
	return tfs.Mkdir(ctx, sub, perm)
}

// OpenFile 处理多租户根列举与租户子树读写；根路径与租户根本身禁止任何写入模式打开。
func (m *MultiFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0
	if isWrite && m.readOnly {
		return nil, os.ErrPermission
	}
	if m.ignoreAppleJunk && isAppleJunkPath(name) {
		if isWrite {
			return nil, os.ErrPermission
		}
		return nil, os.ErrNotExist
	}
	tenant, sub, isRoot := splitTenantPath(name)

	if isRoot {
		if isWrite {
			return nil, os.ErrPermission
		}
		children := make([]os.FileInfo, 0, len(m.names))
		for _, tName := range m.names {
			children = append(children, m.virtualDirInfo(tName))
		}
		return newVirtualDirFile(m.virtualDirInfo("/"), children), nil
	}

	tfs, ok := m.tenants[tenant]
	if !ok {
		return nil, os.ErrNotExist
	}
	if sub == "/" {
		if isWrite {
			return nil, os.ErrPermission
		}
		// 延迟打开底层租户根目录直到 Readdir 被真正调用：
		// x/net/webdav 在 PROPFIND /dav/ (Depth: 1) 遍历子项时会 OpenFile("/<tenant>") 仅做 Stat/属性探测，
		// 若此处急切触发后端 Stat/List，单个离线或熔断租户将拖垮根挂载点列举。
		return &tenantRootFile{
			ctx:  ctx,
			tfs:  tfs,
			flag: flag,
			perm: perm,
			info: m.virtualDirInfo(tenant),
		}, nil
	}
	return tfs.OpenFile(ctx, sub, flag, perm)
}

// RemoveAll 将删除路由至对应租户；禁止删除根路径 / 或已配置的租户根 /<tenant>。
func (m *MultiFS) RemoveAll(ctx context.Context, name string) error {
	if m.readOnly || (m.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot {
		m.log.Warn("refusing to remove multi-tenant root", "path", name)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return os.ErrNotExist
	}
	if sub == "/" {
		m.log.Warn("refusing to remove tenant root", "tenant", tenant, "path", name)
		return os.ErrPermission
	}
	return tfs.RemoveAll(ctx, sub)
}

// Rename 仅允许在同一租户内执行移动/重命名，显式拒绝跨租户 MOVE 与针对根/租户根的改名。
func (m *MultiFS) Rename(ctx context.Context, oldName, newName string) error {
	if m.readOnly || (m.ignoreAppleJunk && (isAppleJunkPath(oldName) || isAppleJunkPath(newName))) {
		return os.ErrPermission
	}
	oldTenant, oldSub, oldIsRoot := splitTenantPath(oldName)
	newTenant, newSub, newIsRoot := splitTenantPath(newName)

	if oldIsRoot || newIsRoot || oldSub == "/" || newSub == "/" {
		return os.ErrPermission
	}
	if oldTenant != newTenant {
		m.log.Warn("refusing cross-tenant webdav rename",
			"srcTenant", oldTenant,
			"dstTenant", newTenant,
			"src", oldName,
			"dst", newName,
		)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[oldTenant]
	if !ok {
		return os.ErrNotExist
	}
	return tfs.Rename(ctx, oldSub, newSub)
}

// Stat 返回根虚拟目录、租户虚拟目录或委托目标租户查询子路径元信息。
func (m *MultiFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if m.ignoreAppleJunk && isAppleJunkPath(name) {
		return nil, os.ErrNotExist
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot {
		return m.virtualDirInfo("/"), nil
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return nil, os.ErrNotExist
	}
	if sub == "/" {
		return m.virtualDirInfo(tenant), nil
	}
	return tfs.Stat(ctx, sub)
}

func (m *MultiFS) virtualDirInfo(name string) os.FileInfo {
	return &davFileInfo{
		entry: provider.Entry{
			Name:    name,
			IsDir:   true,
			ModTime: m.bootTime,
		},
	}
}

// tenantRootFile 懒加载包装租户根打开句柄：Stat 直接返回虚拟租户目录元信息而不触发后端请求，
// 仅在真正调用 Readdir 时才打开底层 *FS 根目录，确保 /dav/ 根列举与离线租户彻底隔离。
type tenantRootFile struct {
	ctx   context.Context
	tfs   *FS
	flag  int
	perm  os.FileMode
	info  os.FileInfo
	inner webdav.File
}

func (f *tenantRootFile) Stat() (os.FileInfo, error) {
	return f.info, nil
}

func (f *tenantRootFile) Read([]byte) (int, error)       { return 0, os.ErrInvalid }
func (f *tenantRootFile) Write([]byte) (int, error)      { return 0, os.ErrPermission }
func (f *tenantRootFile) Seek(int64, int) (int64, error) { return 0, os.ErrInvalid }

func (f *tenantRootFile) Readdir(count int) ([]os.FileInfo, error) {
	if f.inner == nil {
		inner, err := f.tfs.OpenFile(f.ctx, "/", f.flag, f.perm)
		if err != nil {
			return nil, err
		}
		f.inner = inner
	}
	return f.inner.Readdir(count)
}

func (f *tenantRootFile) Close() error {
	if f.inner == nil {
		return nil
	}
	err := f.inner.Close()
	f.inner = nil
	return err
}

// NewMultiHandler 构建多租户 WebDAV HTTP 处理器：
// 1. 在进入 webdav.Handler 前强制执行全局/单租户只读与 Apple 元数据过滤；
// 2. 拦截 COPY/MOVE 防止跨租户越界并优先执行同租户服务端直拷；
// 3. 将底层 provider.ErrUnavailable 统一转换为 HTTP 503 Service Unavailable + Retry-After，避免 x/net/webdav 误报 404/405/500。
func NewMultiHandler(prefix string, mfs *MultiFS, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	cleanPrefix := cleanPOSIX(prefix)
	if cleanPrefix == "/" {
		cleanPrefix = ""
	}
	inner := &webdav.Handler{
		Prefix:     cleanPrefix,
		FileSystem: mfs,
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if err != nil && !os.IsNotExist(err) {
				if errors.Is(err, provider.ErrUnavailable) {
					recordUnavailable(r.Context(), err)
					log.Warn("webdav backend unavailable", "method", r.Method, "path", r.URL.Path, "err", err)
					return
				}
				log.Error("webdav request failed", "method", r.Method, "path", r.URL.Path, "err", err)
			}
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebDAVWriteMethod(r.Method) {
			if mfs.readOnly {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			if sub, ok := stripURLPrefix(r.URL.Path, cleanPrefix); ok {
				if mfs.ignoreAppleJunk && isAppleJunkPath(sub) {
					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
				tenant, _, isRoot := splitTenantPath(sub)
				if !isRoot {
					if tfs, exists := mfs.tenants[tenant]; exists && tfs.readOnly {
						http.Error(w, "Forbidden", http.StatusForbidden)
						return
					}
				}
			}
		}
		switch r.Method {
		case "COPY":
			if handled := handleMultiServerCopy(w, r, mfs, cleanPrefix, log); handled {
				return
			}
		case "MOVE":
			if handled := handleMultiMoveGuard(w, r, mfs, cleanPrefix, log); handled {
				return
			}
		}

		ctx, rec := withUnavailableRecorder(r.Context())
		req := r.WithContext(ctx)
		// PROPFIND/PROPPATCH 响应体为轻量 XML，缓冲后可在遍历中途触发 ErrUnavailable 时整包丢弃并干净返回 503；
		// GET/PUT 等数据流方法严禁缓冲响应体，仅在写响应头前拦截错误状态。
		bufMode := r.Method == "PROPFIND" || r.Method == "PROPPATCH"
		rw := newUnavailableResponseWriter(w, rec, bufMode)
		inner.ServeHTTP(rw, req)
		rw.finish(r)
	})
}

// handleMultiMoveGuard 在进入 webdav.Handler 前显式拦截跨租户或针对根/租户根的 MOVE，确保统一返回 HTTP 403 Forbidden。
func handleMultiMoveGuard(w http.ResponseWriter, r *http.Request, mfs *MultiFS, prefix string, log *slog.Logger) bool {
	hdr := r.Header.Get("Destination")
	if hdr == "" {
		return false
	}
	u, err := url.Parse(hdr)
	if err != nil {
		return false
	}
	if u.Host != "" && u.Host != r.Host {
		return false
	}
	srcRaw, okSrc := stripURLPrefix(r.URL.Path, prefix)
	dstRaw, okDst := stripURLPrefix(u.Path, prefix)
	if !okSrc || !okDst {
		return false
	}
	srcTenant, srcSub, srcIsRoot := splitTenantPath(srcRaw)
	dstTenant, dstSub, dstIsRoot := splitTenantPath(dstRaw)
	if srcIsRoot || dstIsRoot || srcSub == "/" || dstSub == "/" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	if srcTenant != dstTenant {
		log.Warn("refusing cross-tenant webdav move",
			"srcTenant", srcTenant,
			"dstTenant", dstTenant,
			"src", srcRaw,
			"dst", dstRaw,
		)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	if _, ok := mfs.tenants[srcTenant]; !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return true
	}
	return false
}

func handleMultiServerCopy(w http.ResponseWriter, r *http.Request, mfs *MultiFS, prefix string, log *slog.Logger) bool {
	hdr := r.Header.Get("Destination")
	if hdr == "" {
		return false
	}
	u, err := url.Parse(hdr)
	if err != nil {
		return false
	}
	if u.Host != "" && u.Host != r.Host {
		return false
	}

	srcRaw, okSrc := stripURLPrefix(r.URL.Path, prefix)
	dstRaw, okDst := stripURLPrefix(u.Path, prefix)
	if !okSrc || !okDst {
		return false
	}

	srcTenant, srcSub, srcIsRoot := splitTenantPath(srcRaw)
	dstTenant, dstSub, dstIsRoot := splitTenantPath(dstRaw)
	if srcIsRoot || dstIsRoot || srcSub == "/" || dstSub == "/" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	// 严禁跨租户 COPY，避免在后端未显式支持的情况下通过流式下载/上传意外跨越账号边界。
	if srcTenant != dstTenant {
		log.Warn("refusing cross-tenant webdav copy",
			"srcTenant", srcTenant,
			"dstTenant", dstTenant,
			"src", srcRaw,
			"dst", dstRaw,
		)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}

	tfs, ok := mfs.tenants[srcTenant]
	if !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return true
	}
	if mfs.readOnly || tfs.readOnly {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}

	rawDepth := r.Header.Get("Depth")
	trimDepth := strings.TrimSpace(rawDepth)
	depth := strings.ToLower(trimDepth)
	if depth != "" && depth != "infinity" && depth != "0" {
		return false
	}

	srcRes := tfs.resolvePath(srcSub)
	dstRes := tfs.resolvePath(dstSub)
	if srcRes.kind != pathProvider || dstRes.kind != pathProvider {
		return false
	}
	if srcRes.remotePath == dstRes.remotePath {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}

	ctx := r.Context()
	overwrite := r.Header.Get("Overwrite") != "F"
	_, statErr := tfs.statProvider(ctx, dstRes.remotePath)
	dstExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
		if errors.Is(statErr, provider.ErrUnavailable) {
			log.Warn("webdav copy destination backend unavailable", "tenant", srcTenant, "dst", dstRes.remotePath, "err", statErr)
			writeServiceUnavailable(w, r, statErr)
			return true
		}
		log.Error("webdav copy stat destination failed", "tenant", srcTenant, "dst", dstRes.remotePath, "err", statErr)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return true
	}
	if dstExists && !overwrite {
		http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
		return true
	}

	if err := tfs.prov.Copy(ctx, srcRes.remotePath, dstRes.remotePath); err != nil {
		if errors.Is(err, provider.ErrUnavailable) {
			log.Warn("webdav copy backend unavailable", "tenant", srcTenant, "src", srcRes.remotePath, "dst", dstRes.remotePath, "err", err)
			writeServiceUnavailable(w, r, err)
			return true
		}
		if errors.Is(err, provider.ErrNotSupported) {
			// 当驱动不支持同租户服务端直拷时，记录日志并交由标准 WebDAV 流式复制处理。
			log.Info("provider copy unsupported, delegating to stream copy",
				"tenant", srcTenant,
				"src", srcRes.remotePath,
				"dst", dstRes.remotePath,
			)
			return false
		}
		if errors.Is(err, provider.ErrNotFound) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return true
		}
		if errors.Is(err, provider.ErrAlreadyExists) {
			http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
			return true
		}
		log.Error("webdav copy failed", "tenant", srcTenant, "src", srcRes.remotePath, "dst", dstRes.remotePath, "err", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return true
	}

	tfs.cache.Invalidate(dstRes.remotePath)
	if dstExists {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	w.WriteHeader(http.StatusCreated)
	return true
}

func isWebDAVWriteMethod(method string) bool {
	switch method {
	case http.MethodPut, http.MethodDelete, "MKCOL", "MOVE", "COPY", "PROPPATCH":
		return true
	default:
		return false
	}
}

func splitTenantPath(name string) (tenant string, sub string, isRoot bool) {
	p := cleanPOSIX(name)
	if p == "/" {
		return "", "", true
	}
	trimmed := strings.TrimPrefix(p, "/")
	t, rest, hasRest := strings.Cut(trimmed, "/")
	if !hasRest || rest == "" {
		return t, "/", false
	}
	return t, "/" + rest, false
}

func stripURLPrefix(rawPath string, prefix string) (string, bool) {
	if prefix == "" {
		return rawPath, true
	}
	if strings.HasPrefix(rawPath, prefix) {
		rest := strings.TrimPrefix(rawPath, prefix)
		if rest == "" || strings.HasPrefix(rest, "/") {
			return rest, true
		}
	}
	return "", false
}

type unavailableCtxKey struct{}

// unavailableRecorder 挂载在单次 WebDAV 请求上下文中，用于捕获底层存储返回的 provider.ErrUnavailable。
type unavailableRecorder struct {
	mu  sync.Mutex
	err error
}

func withUnavailableRecorder(ctx context.Context) (context.Context, *unavailableRecorder) {
	rec := &unavailableRecorder{}
	return context.WithValue(ctx, unavailableCtxKey{}, rec), rec
}

func recordUnavailable(ctx context.Context, err error) {
	if ctx == nil || !errors.Is(err, provider.ErrUnavailable) {
		return
	}
	rec, ok := ctx.Value(unavailableCtxKey{}).(*unavailableRecorder)
	if !ok || rec == nil {
		return
	}
	rec.mu.Lock()
	if rec.err == nil {
		rec.err = err
	}
	rec.mu.Unlock()
}

func (r *unavailableRecorder) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// unavailableResponseWriter 拦截 x/net/webdav 针对未知错误默认写出的 404/405/500 状态码，
// 并在 PROPFIND/PROPPATCH 模式下缓冲 XML 响应体，防止遍历中途熔断导致客户端收到残缺 207 响应。
type unavailableResponseWriter struct {
	w           http.ResponseWriter
	rec         *unavailableRecorder
	bufferMode  bool
	hdr         http.Header
	buf         bytes.Buffer
	status      int
	wroteHeader bool
	suppressed  bool
}

func newUnavailableResponseWriter(w http.ResponseWriter, rec *unavailableRecorder, bufferMode bool) *unavailableResponseWriter {
	rw := &unavailableResponseWriter{
		w:          w,
		rec:        rec,
		bufferMode: bufferMode,
	}
	if bufferMode {
		rw.hdr = make(http.Header)
	}
	return rw
}

func (rw *unavailableResponseWriter) Header() http.Header {
	if rw.bufferMode {
		return rw.hdr
	}
	return rw.w.Header()
}

func (rw *unavailableResponseWriter) WriteHeader(code int) {
	if rw.bufferMode {
		// x/net/webdav 在 PROPFIND 遍历中途出错时会先写 207 XML 再由 ServeHTTP 补写 500，
		// 缓冲模式下检测到后续错误状态码时丢弃残缺 XML，保证客户端收到完整一致的错误响应。
		if rw.status == 0 || (rw.status == webdav.StatusMulti && code >= 400) {
			rw.status = code
			rw.buf.Reset()
			rw.hdr.Del("Content-Type")
		}
		return
	}
	if rw.wroteHeader || rw.suppressed {
		return
	}
	if rw.rec.Err() != nil {
		rw.suppressed = true
		return
	}
	rw.wroteHeader = true
	rw.w.WriteHeader(code)
}

func (rw *unavailableResponseWriter) Write(p []byte) (int, error) {
	if rw.bufferMode {
		if rw.status == 0 {
			rw.status = http.StatusOK
		}
		return rw.buf.Write(p)
	}
	if rw.suppressed {
		return len(p), nil
	}
	if !rw.wroteHeader {
		if rw.rec.Err() != nil {
			rw.suppressed = true
			return len(p), nil
		}
		rw.wroteHeader = true
	}
	return rw.w.Write(p)
}

func (rw *unavailableResponseWriter) finish(r *http.Request) {
	if uErr := rw.rec.Err(); uErr != nil {
		if rw.bufferMode || !rw.wroteHeader {
			// 清理 webdav.Handler 可能提前写入的资源头，确保 503 响应语义干净。
			rw.w.Header().Del("ETag")
			rw.w.Header().Del("Content-Length")
			rw.w.Header().Del("Content-Type")
			writeServiceUnavailable(rw.w, r, uErr)
			return
		}
		return
	}
	if !rw.bufferMode {
		return
	}
	dstHdr := rw.w.Header()
	for k, vals := range rw.hdr {
		cp := make([]string, len(vals))
		copy(cp, vals)
		dstHdr[k] = cp
	}
	if rw.status != 0 {
		rw.w.WriteHeader(rw.status)
	}
	if rw.buf.Len() > 0 {
		_, _ = rw.w.Write(rw.buf.Bytes())
	}
}

func retryAfterSeconds(err error) int {
	var ue *provider.UnavailableError
	if errors.As(err, &ue) && ue != nil && ue.RetryAfter > 0 {
		secs := int(math.Ceil(ue.RetryAfter.Seconds()))
		if secs >= 1 {
			return secs
		}
	}
	return 1
}

// writeServiceUnavailable 向客户端返回标准 503 Service Unavailable 与向上取整（最小 1 秒）的 Retry-After 头。
func writeServiceUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	secs := retryAfterSeconds(err)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
}
