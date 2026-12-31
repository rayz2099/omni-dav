package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"omni-dav/internal/config"
)

func TestHealthzAndBasicAuth(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:    ":0",
			DavPrefix: "/dav",
			Hostname:  "lewis",
			Username:  "linran",
			Password:  "s3cr3t-pass",
		},
		Tenants: map[string]config.TenantConfig{
			"work": {Baidu: &config.BaiduConfig{RemoteRoot: "/dav"}},
			"main": {Baidu: &config.BaiduConfig{RemoteRoot: "/dav"}},
		},
	}

	davDummy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("dav-ok:" + r.URL.Path))
	})

	srv, err := New(cfg, davDummy, nil)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// /healthz 不应被 BasicAuth 拦截，且返回 200 JSON 并携带排序后的 tenants 列表。
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status=%d want 200", rec.Code)
	}
	var payload struct {
		Status   string   `json:"status"`
		Hostname string   `json:"hostname"`
		Tenants  []string `json:"tenants"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /healthz json: %v", err)
	}
	wantTenants := []string{"main", "work"}
	if payload.Status != "ok" || payload.Hostname != "lewis" || !reflect.DeepEqual(payload.Tenants, wantTenants) {
		t.Fatalf("unexpected /healthz payload: %+v", payload)
	}

	// 未携带凭据访问 /dav 应返回 401。
	req = httptest.NewRequest("PROPFIND", "/dav", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /dav status=%d want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Basic") {
		t.Fatalf("missing WWW-Authenticate header: %q", got)
	}

	// 错误凭据应返回 401。
	req = httptest.NewRequest(http.MethodGet, "/dav/lewis/a.txt", nil)
	req.SetBasicAuth("linran", "wrong")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad credentials status=%d want 401", rec.Code)
	}

	// 正确凭据访问 /dav 与 /dav/... 均应放行。
	req = httptest.NewRequest(http.MethodGet, "/dav/lewis/a.txt", nil)
	req.SetBasicAuth("linran", "s3cr3t-pass")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "dav-ok:/dav/lewis/a.txt" {
		t.Fatalf("authenticated /dav status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 未注入 WithStatusProvider 时，已鉴权访问 /status 应显式返回 503。
	req = httptest.NewRequest(http.MethodGet, "/status", nil)
	req.SetBasicAuth("linran", "s3cr3t-pass")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /status code=%d want 503", rec.Code)
	}
}

func TestStatusEndpointWithProviderAndAuth(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:    ":0",
			DavPrefix: "/dav",
			Hostname:  "lewis",
			Username:  "linran",
			Password:  "s3cr3t-pass",
		},
		Tenants: map[string]config.TenantConfig{
			"main": {Baidu: &config.BaiduConfig{RemoteRoot: "/dav"}},
		},
	}
	davDummy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	statusOpt := WithStatusProvider(func() any {
		return map[string]any{
			"hostname":    "lewis",
			"queueLength": 2,
		}
	})
	srv, err := New(cfg, davDummy, nil, statusOpt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// 未携带凭据访问 /status 应被 BasicAuth 拒绝并返回 401。
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /status code=%d want 401", rec.Code)
	}

	// 已鉴权 GET /status 应返回 200 JSON 并携带最新状态字段。
	req = httptest.NewRequest(http.MethodGet, "/status", nil)
	req.SetBasicAuth("linran", "s3cr3t-pass")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status code=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected application/json Content-Type, got %q", ct)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /status json: %v", err)
	}
	if got["hostname"] != "lewis" || got["queueLength"] != float64(2) {
		t.Fatalf("unexpected /status payload: %+v", got)
	}

	// HEAD /status 仅返回 200 响应头且无响应体。
	req = httptest.NewRequest(http.MethodHead, "/status", nil)
	req.SetBasicAuth("linran", "s3cr3t-pass")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD /status code=%d bodyLen=%d", rec.Code, rec.Body.Len())
	}

	// POST /status 应被拒绝并返回 405。
	req = httptest.NewRequest(http.MethodPost, "/status", nil)
	req.SetBasicAuth("linran", "s3cr3t-pass")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /status code=%d want 405", rec.Code)
	}
}
