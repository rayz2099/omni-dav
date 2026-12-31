package dav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"omni-dav/internal/provider"
)

func TestNegativeListCacheLookupSkipsProviderStat(t *testing.T) {
	prov := newMockProvider()
	prov.seedFile("/photos/DSC001.jpg", []byte("jpeg"))

	tfs, err := NewTenantFS("main", prov, "mac", nil, WithCacheTTL(30*time.Second))
	if err != nil {
		t.Fatalf("NewTenantFS: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// PROPFIND Depth:1 写入 /photos 的目录列表缓存。
	resp, _ := doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/photos/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND status=%d", resp.StatusCode)
	}

	prov.mu.Lock()
	statBefore := prov.statCalls
	prov.mu.Unlock()

	// 访问目录缓存中不存在的文件时，负向命中直接返回 404，不再穿透 prov.Stat。
	resp, _ = doDAV(t, client, "GET", srv.URL+"/dav/main/photos/missing.jpg", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing file, got %d", resp.StatusCode)
	}

	prov.mu.Lock()
	statAfter := prov.statCalls
	prov.mu.Unlock()
	if statAfter != statBefore {
		t.Fatalf("expected negative ListCache lookup to skip prov.Stat, statCalls went %d -> %d", statBefore, statAfter)
	}
}

func TestAppleJunkShortCircuit(t *testing.T) {
	prov := newMockProvider()
	prov.seedDir("/photos")
	prov.seedFile("/photos/.DS_Store", []byte("should-only-appear-when-disabled"))

	tfs, err := NewTenantFS("main", prov, "mac", nil)
	if err != nil {
		t.Fatalf("NewTenantFS: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	junkReadURLs := []string{
		"/dav/main/photos/.DS_Store",
		"/dav/main/photos/._DSC001.jpg",
		"/dav/main/.Spotlight-V100/VolumeConfiguration.plist",
		"/dav/main/.Trashes",
		"/dav/main/.ql_disablethumbnails",
		"/dav/main/photos/desktop.ini",
		"/dav/main/photos/Desktop.ini",
		"/dav/main/photos/Thumbs.db",
	}
	for _, u := range junkReadURLs {
		resp, _ := doDAV(t, client, "GET", srv.URL+u, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status=%d, want 404", u, resp.StatusCode)
		}
		resp, _ = doDAV(t, client, "PROPFIND", srv.URL+u, "", map[string]string{"Depth": "0"})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("PROPFIND %s status=%d, want 404", u, resp.StatusCode)
		}
	}

	// 写入苹果/Windows 元数据文件必须被拒绝且不触达后端。
	for _, m := range []string{"PUT", "MKCOL", "DELETE"} {
		for _, target := range []string{"/dav/main/photos/._IMG.jpg", "/dav/main/photos/desktop.ini", "/dav/main/photos/Thumbs.db"} {
			resp, _ := doDAV(t, client, m, srv.URL+target, "junk", nil)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s junk status=%d, want 403", m, target, resp.StatusCode)
			}
		}
	}

	prov.mu.Lock()
	totalCalls := prov.statCalls + prov.listCalls + len(prov.openCalls)
	prov.mu.Unlock()
	if totalCalls != 0 {
		t.Fatalf("expected 0 provider calls for Apple junk paths, got %d", totalCalls)
	}

	// 显式关闭 ignoreAppleJunk 后应正常透传到 provider。
	tfsOff, err := NewTenantFS("main", prov, "mac", nil, WithIgnoreAppleJunk(false))
	if err != nil {
		t.Fatalf("NewTenantFS off: %v", err)
	}
	mfsOff, err := NewMultiFS(map[string]*FS{"main": tfsOff}, nil, WithMultiIgnoreAppleJunk(false))
	if err != nil {
		t.Fatalf("NewMultiFS off: %v", err)
	}
	srvOff := httptest.NewServer(NewMultiHandler("/dav", mfsOff, nil))
	defer srvOff.Close()

	resp, body := doDAV(t, srvOff.Client(), "GET", srvOff.URL+"/dav/main/photos/.DS_Store", "", nil)
	if resp.StatusCode != http.StatusOK || body != "should-only-appear-when-disabled" {
		t.Fatalf("expected 200 when ignoreAppleJunk=false, got status=%d body=%q", resp.StatusCode, body)
	}
}

func TestReadOnlyModeBlocksAllWrites(t *testing.T) {
	prov := newMockProvider()
	prov.seedFile("/photos/DSC001.jpg", []byte("photo-bytes"))

	tfs, err := NewTenantFS("main", prov, "mac", nil, WithReadOnly(true))
	if err != nil {
		t.Fatalf("NewTenantFS: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil, WithMultiReadOnly(true))
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// 读操作正常放行。
	resp, body := doDAV(t, client, "GET", srv.URL+"/dav/main/photos/DSC001.jpg", "", nil)
	if resp.StatusCode != http.StatusOK || body != "photo-bytes" {
		t.Fatalf("GET in readOnly failed: status=%d body=%q", resp.StatusCode, body)
	}
	resp, _ = doDAV(t, client, "HEAD", srv.URL+"/dav/main/photos/DSC001.jpg", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD in readOnly failed: status=%d", resp.StatusCode)
	}
	resp, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/photos/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND in readOnly failed: status=%d", resp.StatusCode)
	}

	// 全部写操作返回 403 Forbidden。
	writeReqs := []struct {
		method string
		url    string
		hdr    map[string]string
	}{
		{"PUT", "/dav/main/photos/new.jpg", nil},
		{"DELETE", "/dav/main/photos/DSC001.jpg", nil},
		{"MKCOL", "/dav/main/photos/sub", nil},
		{"MOVE", "/dav/main/photos/DSC001.jpg", map[string]string{"Destination": srv.URL + "/dav/main/photos/moved.jpg"}},
		{"COPY", "/dav/main/photos/DSC001.jpg", map[string]string{"Destination": srv.URL + "/dav/main/photos/copied.jpg"}},
		{"PROPPATCH", "/dav/main/photos/DSC001.jpg", nil},
	}
	for _, tc := range writeReqs {
		resp, _ := doDAV(t, client, tc.method, srv.URL+tc.url, "data", tc.hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s in readOnly status=%d, want 403", tc.method, tc.url, resp.StatusCode)
		}
	}

	// 验证底层文件系统方法也直接拒绝写入。
	if err := mfs.Mkdir(context.Background(), "/main/photos/sub", 0o755); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("MultiFS.Mkdir err=%v, want os.ErrPermission", err)
	}
	if err := mfs.RemoveAll(context.Background(), "/main/photos/DSC001.jpg"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("MultiFS.RemoveAll err=%v, want os.ErrPermission", err)
	}
	if err := mfs.Rename(context.Background(), "/main/photos/DSC001.jpg", "/main/photos/x.jpg"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("MultiFS.Rename err=%v, want os.ErrPermission", err)
	}
}

func TestPerTenantReadOnlyIsolation(t *testing.T) {
	roProv := newMockProvider()
	roProv.seedFile("/bucket/doc.txt", []byte("readonly-data"))
	rwProv := newMockProvider()
	rwProv.seedFile("/bucket/doc.txt", []byte("writable-data"))

	roFS, err := NewTenantFS("archive", roProv, "", nil, WithReadOnly(true))
	if err != nil {
		t.Fatalf("NewTenantFS archive: %v", err)
	}
	rwFS, err := NewTenantFS("work", rwProv, "", nil, WithReadOnly(false))
	if err != nil {
		t.Fatalf("NewTenantFS work: %v", err)
	}
	// 全局 readOnly=false，仅 archive 租户启用单租户只读。
	mfs, err := NewMultiFS(map[string]*FS{
		"archive": roFS,
		"work":    rwFS,
	}, nil, WithMultiReadOnly(false))
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// 只读租户读操作正常。
	resp, body := doDAV(t, client, "GET", srv.URL+"/dav/archive/bucket/doc.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "readonly-data" {
		t.Fatalf("GET archive failed: status=%d body=%q", resp.StatusCode, body)
	}

	// 只读租户全部写操作返回 403 Forbidden。
	roWrites := []struct {
		method string
		path   string
		hdr    map[string]string
	}{
		{"PUT", "/dav/archive/bucket/new.txt", nil},
		{"MKCOL", "/dav/archive/bucket/sub", nil},
		{"DELETE", "/dav/archive/bucket/doc.txt", nil},
		{"MOVE", "/dav/archive/bucket/doc.txt", map[string]string{"Destination": srv.URL + "/dav/archive/bucket/moved.txt"}},
		{"COPY", "/dav/archive/bucket/doc.txt", map[string]string{"Destination": srv.URL + "/dav/archive/bucket/copied.txt"}},
		{"PROPPATCH", "/dav/archive/bucket/doc.txt", nil},
	}
	for _, tc := range roWrites {
		resp, _ = doDAV(t, client, tc.method, srv.URL+tc.path, "payload", tc.hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s on read-only tenant status=%d want 403", tc.method, tc.path, resp.StatusCode)
		}
	}
	if roProv.copyCalls != 0 {
		t.Fatalf("read-only tenant COPY must not invoke provider.Copy, got %d", roProv.copyCalls)
	}

	// 底层文件系统接口对只读租户直接返回 os.ErrPermission。
	ctx := context.Background()
	if err := mfs.Mkdir(ctx, "/archive/bucket/sub", 0o755); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Mkdir archive err=%v want os.ErrPermission", err)
	}
	if _, err := mfs.OpenFile(ctx, "/archive/bucket/new.txt", os.O_CREATE|os.O_WRONLY, 0o644); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("OpenFile write archive err=%v want os.ErrPermission", err)
	}
	if err := mfs.RemoveAll(ctx, "/archive/bucket/doc.txt"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RemoveAll archive err=%v want os.ErrPermission", err)
	}
	if err := mfs.Rename(ctx, "/archive/bucket/doc.txt", "/archive/bucket/renamed.txt"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Rename archive err=%v want os.ErrPermission", err)
	}

	// 同一网关内的可写租户 work 写操作全部正常放行。
	resp, _ = doDAV(t, client, "MKCOL", srv.URL+"/dav/work/bucket/sub", "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("MKCOL work status=%d want 201", resp.StatusCode)
	}
	resp, _ = doDAV(t, client, "PUT", srv.URL+"/dav/work/bucket/sub/a.txt", "hello-work", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT work status=%d want 201", resp.StatusCode)
	}
	resp, _ = doDAV(t, client, "COPY", srv.URL+"/dav/work/bucket/sub/a.txt", "", map[string]string{
		"Destination": srv.URL + "/dav/work/bucket/sub/b.txt",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("COPY work status=%d want 201", resp.StatusCode)
	}
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/work/bucket/sub/b.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "hello-work" {
		t.Fatalf("GET work copied file status=%d body=%q", resp.StatusCode, body)
	}
}

type unavailableProvider struct {
	err   error
	calls int
}

func (p *unavailableProvider) Name() string { return "offline-s3" }
func (p *unavailableProvider) Stat(context.Context, string) (*provider.Entry, error) {
	p.calls++
	return nil, p.err
}
func (p *unavailableProvider) List(context.Context, string) ([]provider.Entry, error) {
	p.calls++
	return nil, p.err
}
func (p *unavailableProvider) Open(context.Context, string, int64, int64) (io.ReadCloser, *provider.Entry, error) {
	p.calls++
	return nil, nil, p.err
}
func (p *unavailableProvider) Put(context.Context, string, io.Reader, int64, time.Time) (*provider.Entry, error) {
	p.calls++
	return nil, p.err
}
func (p *unavailableProvider) Mkdir(context.Context, string) error {
	p.calls++
	return p.err
}
func (p *unavailableProvider) Remove(context.Context, string) error {
	p.calls++
	return p.err
}
func (p *unavailableProvider) Move(context.Context, string, string) error {
	p.calls++
	return p.err
}
func (p *unavailableProvider) Copy(context.Context, string, string) error {
	p.calls++
	return p.err
}

func TestUnavailableProviderReturns503AndRetryAfterWithoutBlockingRoot(t *testing.T) {
	offlineErr := &provider.UnavailableError{
		RetryAfter: 12500 * time.Millisecond, // ceil -> 13s
		Reason:     "circuit open",
		Err:        errors.New("dial tcp 10.0.0.5:9000: i/o timeout"),
	}
	offProv := &unavailableProvider{err: offlineErr}
	okProv := newMockProvider()
	okProv.seedFile("/notes/hello.txt", []byte("online-ok"))

	offFS, err := NewTenantFS("intranet", offProv, "", nil)
	if err != nil {
		t.Fatalf("NewTenantFS intranet: %v", err)
	}
	okFS, err := NewTenantFS("main", okProv, "", nil)
	if err != nil {
		t.Fatalf("NewTenantFS main: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{
		"intranet": offFS,
		"main":     okFS,
	}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}

	var errLog bytes.Buffer
	srv := httptest.NewUnstartedServer(NewMultiHandler("/dav", mfs, nil))
	srv.Config.ErrorLog = log.New(&errLog, "", 0)
	srv.Start()
	defer srv.Close()
	client := srv.Client()

	// 1. /dav/ 根路径 PROPFIND（Depth 0 与 Depth 1）绝不触达任何后端，离线租户不会阻塞根目录列举。
	for _, depth := range []string{"0", "1"} {
		resp, body := doDAV(t, client, "PROPFIND", srv.URL+"/dav/", "", map[string]string{"Depth": depth})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND /dav/ Depth=%s status=%d body=%s", depth, resp.StatusCode, body)
		}
		if depth == "1" && (!strings.Contains(body, "/dav/intranet/") || !strings.Contains(body, "/dav/main/")) {
			t.Fatalf("expected both tenants in /dav/ propfind, got:\n%s", body)
		}
	}
	if offProv.calls != 0 || okProv.statCalls != 0 || okProv.listCalls != 0 {
		t.Fatalf("root PROPFIND must not touch providers (off=%d okStat=%d okList=%d)",
			offProv.calls, okProv.statCalls, okProv.listCalls)
	}

	// 在线租户不受离线租户影响。
	resp, body := doDAV(t, client, "GET", srv.URL+"/dav/main/notes/hello.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "online-ok" {
		t.Fatalf("online tenant GET failed: status=%d body=%q", resp.StatusCode, body)
	}

	// 2. 离线租户所有 WebDAV 方法均返回 503 Service Unavailable + Retry-After: 13，且不混入残缺 XML。
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		hdr    map[string]string
	}{
		{
			name:   "PROPFIND tenant root depth 1",
			method: "PROPFIND",
			path:   "/dav/intranet/",
			hdr:    map[string]string{"Depth": "1"},
		},
		{
			name:   "PROPFIND subpath depth 0",
			method: "PROPFIND",
			path:   "/dav/intranet/bucket/a.txt",
			hdr:    map[string]string{"Depth": "0"},
		},
		{
			name:   "GET file",
			method: "GET",
			path:   "/dav/intranet/bucket/a.txt",
		},
		{
			name:   "HEAD file",
			method: "HEAD",
			path:   "/dav/intranet/bucket/a.txt",
		},
		{
			name:   "PUT root file (fails in Close/Put)",
			method: "PUT",
			path:   "/dav/intranet/top.txt",
			body:   "hello",
		},
		{
			name:   "PUT nested file (fails in OpenFile/Stat)",
			method: "PUT",
			path:   "/dav/intranet/bucket/nested.txt",
			body:   "hello",
		},
		{
			name:   "MKCOL dir",
			method: "MKCOL",
			path:   "/dav/intranet/newdir",
		},
		{
			name:   "DELETE file",
			method: "DELETE",
			path:   "/dav/intranet/bucket/a.txt",
		},
		{
			name:   "MOVE file",
			method: "MOVE",
			path:   "/dav/intranet/bucket/a.txt",
			hdr:    map[string]string{"Destination": srv.URL + "/dav/intranet/bucket/b.txt"},
		},
		{
			name:   "COPY file",
			method: "COPY",
			path:   "/dav/intranet/bucket/a.txt",
			hdr:    map[string]string{"Destination": srv.URL + "/dav/intranet/bucket/b.txt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doDAV(t, client, tc.method, srv.URL+tc.path, tc.body, tc.hdr)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("%s %s status=%d want 503; body=%q", tc.method, tc.path, resp.StatusCode, body)
			}
			if got := resp.Header.Get("Retry-After"); got != "13" {
				t.Fatalf("%s %s Retry-After=%q want %q", tc.method, tc.path, got, "13")
			}
			if strings.Contains(body, "<D:multistatus") {
				t.Fatalf("%s %s leaked partial XML in 503 body: %q", tc.method, tc.path, body)
			}
		})
	}

	// 验证 Retry-After 最小兜底为 1 秒（即使 RetryAfter=0 或裸 ErrUnavailable）。
	if got := retryAfterSeconds(provider.ErrUnavailable); got != 1 {
		t.Fatalf("retryAfterSeconds(ErrUnavailable)=%d want 1", got)
	}
	if got := retryAfterSeconds(&provider.UnavailableError{RetryAfter: 100 * time.Millisecond}); got != 1 {
		t.Fatalf("retryAfterSeconds(100ms)=%d want 1", got)
	}
	if strings.Contains(errLog.String(), "superfluous response.WriteHeader") {
		t.Fatalf("unexpected superfluous WriteHeader warning:\n%s", errLog.String())
	}
}
