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
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"omni-dav/internal/provider"
)

type openCall struct {
	path   string
	offset int64
	length int64
}

type memItem struct {
	data    []byte
	isDir   bool
	modTime time.Time
}

type mockProvider struct {
	mu        sync.Mutex
	items     map[string]*memItem
	statCalls int
	listCalls int
	openCalls []openCall
	copyCalls int
	copyErr   error
}

func newMockProvider() *mockProvider {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	return &mockProvider{
		items: map[string]*memItem{
			"/": {isDir: true, modTime: now},
		},
	}
}

func (m *mockProvider) Name() string { return "mock" }

func (m *mockProvider) seedDir(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureDirLocked(p)
}

func (m *mockProvider) seedFile(p string, content []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureDirLocked(path.Dir(p))
	cp := append([]byte(nil), content...)
	m.items[cleanPOSIX(p)] = &memItem{
		data:    cp,
		isDir:   false,
		modTime: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
	}
}

func (m *mockProvider) ensureDirLocked(p string) {
	p = cleanPOSIX(p)
	if p == "/" {
		return
	}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	cur := ""
	for _, seg := range parts {
		cur += "/" + seg
		if _, ok := m.items[cur]; !ok {
			m.items[cur] = &memItem{isDir: true, modTime: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)}
		}
	}
}

func (m *mockProvider) Stat(_ context.Context, p string) (*provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statCalls++

	cp := cleanPOSIX(p)
	it, ok := m.items[cp]
	if !ok {
		return nil, provider.ErrNotFound
	}
	return &provider.Entry{
		Name:    path.Base(cp),
		Path:    cp,
		Size:    int64(len(it.data)),
		IsDir:   it.isDir,
		ModTime: it.modTime,
	}, nil
}

func (m *mockProvider) List(_ context.Context, dirPath string) ([]provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++

	cp := cleanPOSIX(dirPath)
	it, ok := m.items[cp]
	if !ok {
		return nil, provider.ErrNotFound
	}
	if !it.isDir {
		return nil, errors.New("not a directory")
	}

	prefix := cp
	if prefix != "/" {
		prefix += "/"
	}
	var out []provider.Entry
	for k, v := range m.items {
		if k == cp || !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if strings.Contains(rest, "/") {
			continue
		}
		out = append(out, provider.Entry{
			Name:    rest,
			Path:    k,
			Size:    int64(len(v.data)),
			IsDir:   v.isDir,
			ModTime: v.modTime,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *mockProvider) Open(_ context.Context, p string, offset, length int64) (io.ReadCloser, *provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openCalls = append(m.openCalls, openCall{path: cleanPOSIX(p), offset: offset, length: length})

	cp := cleanPOSIX(p)
	it, ok := m.items[cp]
	if !ok {
		return nil, nil, provider.ErrNotFound
	}
	if it.isDir {
		return nil, nil, errors.New("cannot open dir")
	}
	if offset < 0 || offset > int64(len(it.data)) {
		return nil, nil, errors.New("offset out of range")
	}
	end := int64(len(it.data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	slice := append([]byte(nil), it.data[offset:end]...)
	entry := &provider.Entry{
		Name:    path.Base(cp),
		Path:    cp,
		Size:    int64(len(it.data)),
		ModTime: it.modTime,
	}
	return io.NopCloser(bytes.NewReader(slice)), entry, nil
}

func (m *mockProvider) Put(_ context.Context, p string, r io.Reader, size int64, mtime time.Time) (*provider.Entry, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if size >= 0 && int64(len(data)) != size {
		return nil, errors.New("size mismatch")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	cp := cleanPOSIX(p)
	m.ensureDirLocked(path.Dir(cp))
	if mtime.IsZero() {
		mtime = time.Now().UTC()
	}
	m.items[cp] = &memItem{data: data, isDir: false, modTime: mtime}
	return &provider.Entry{
		Name:    path.Base(cp),
		Path:    cp,
		Size:    int64(len(data)),
		ModTime: mtime,
	}, nil
}

func (m *mockProvider) Mkdir(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureDirLocked(p)
	return nil
}

func (m *mockProvider) Remove(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := cleanPOSIX(p)
	if _, ok := m.items[cp]; !ok {
		return provider.ErrNotFound
	}
	delete(m.items, cp)
	prefix := cp + "/"
	for k := range m.items {
		if strings.HasPrefix(k, prefix) {
			delete(m.items, k)
		}
	}
	return nil
}

func (m *mockProvider) Move(_ context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := cleanPOSIX(src)
	d := cleanPOSIX(dst)
	it, ok := m.items[s]
	if !ok {
		return provider.ErrNotFound
	}
	m.ensureDirLocked(path.Dir(d))
	m.items[d] = it
	delete(m.items, s)
	if it.isDir {
		prefix := s + "/"
		for k, v := range m.items {
			if strings.HasPrefix(k, prefix) {
				rel := strings.TrimPrefix(k, prefix)
				m.items[d+"/"+rel] = v
				delete(m.items, k)
			}
		}
	}
	return nil
}

func (m *mockProvider) Copy(_ context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.copyCalls++
	if m.copyErr != nil {
		return m.copyErr
	}
	s := cleanPOSIX(src)
	d := cleanPOSIX(dst)
	it, ok := m.items[s]
	if !ok {
		return provider.ErrNotFound
	}
	m.ensureDirLocked(path.Dir(d))
	cp := &memItem{
		data:    append([]byte(nil), it.data...),
		isDir:   it.isDir,
		modTime: it.modTime,
	}
	m.items[d] = cp
	return nil
}

func newSingleTenantTestServer(t *testing.T, prov *mockProvider, ttl time.Duration, now func() time.Time) (*httptest.Server, *MultiFS) {
	t.Helper()
	mounts := []DirMount{
		{Name: "notes", RemotePath: "/lewis/home/linran/notes"},
	}
	tfs, err := NewTenantFS("main", prov, "lewis", mounts, WithCacheTTL(ttl), WithClock(now))
	if err != nil {
		t.Fatalf("NewTenantFS: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	return httptest.NewServer(NewMultiHandler("/dav", mfs, nil)), mfs
}

func doDAV(t *testing.T, client *http.Client, method, urlStr, body string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, urlStr, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, urlStr, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, urlStr, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, urlStr, err)
	}
	return resp, string(raw)
}

func TestVirtualRootAndMountRouting(t *testing.T) {
	prov := newMockProvider()
	prov.seedFile("/lewis/home/linran/notes/readme.md", []byte("hello world"))
	prov.seedFile("/raw/extra.txt", []byte("raw data"))

	srv, _ := newSingleTenantTestServer(t, prov, DefaultCacheTTL, nil)
	defer srv.Close()
	client := srv.Client()

	// PROPFIND /dav/ 应列举租户目录 main。
	resp, body := doDAV(t, client, "PROPFIND", srv.URL+"/dav/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/ status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "/dav/main/") {
		t.Fatalf("expected /dav/main/ in root propfind, got:\n%s", body)
	}

	// PROPFIND /dav/main/ 应暴露主机目录 lewis。
	resp, body = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/main/ status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "/dav/main/lewis/") {
		t.Fatalf("expected /dav/main/lewis/ in tenant propfind, got:\n%s", body)
	}

	// PROPFIND /dav/main/lewis/ 应暴露已配置目录 notes。
	resp, body = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/lewis/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/main/lewis/ status=%d", resp.StatusCode)
	}
	if !strings.Contains(body, "/dav/main/lewis/notes/") {
		t.Fatalf("expected /dav/main/lewis/notes/ in host propfind, got:\n%s", body)
	}

	// PROPFIND /dav/main/lewis/notes/ 应映射到云端 /lewis/home/linran/notes。
	resp, body = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/lewis/notes/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND notes status=%d", resp.StatusCode)
	}
	if !strings.Contains(body, "readme.md") {
		t.Fatalf("expected readme.md in notes listing, got:\n%s", body)
	}
	if len(prov.openCalls) != 0 {
		t.Fatalf("PROPFIND must not trigger Open calls, got %v", prov.openCalls)
	}

	// 透传路径 /dav/main/raw/extra.txt 可直接读取。
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/raw/extra.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "raw data" {
		t.Fatalf("passthrough GET status=%d body=%q", resp.StatusCode, body)
	}
}

func TestGetHeadAndRangeRequests(t *testing.T) {
	prov := newMockProvider()
	prov.seedFile("/lewis/home/linran/notes/data.bin", []byte("0123456789abcdef"))

	srv, _ := newSingleTenantTestServer(t, prov, DefaultCacheTTL, nil)
	defer srv.Close()
	client := srv.Client()
	target := srv.URL + "/dav/main/lewis/notes/data.bin"

	// HEAD 不应触发远端流打开。
	resp, body := doDAV(t, client, "HEAD", target, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status=%d", resp.StatusCode)
	}
	if resp.ContentLength != 16 || body != "" {
		t.Fatalf("unexpected HEAD content-length=%d body=%q", resp.ContentLength, body)
	}
	if len(prov.openCalls) != 0 {
		t.Fatalf("HEAD must not open remote stream, got %v", prov.openCalls)
	}

	// Range 请求应向 StorageProvider.Open 传递精确起始偏移。
	resp, body = doDAV(t, client, "GET", target, "", map[string]string{"Range": "bytes=6-10"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range GET status=%d body=%q", resp.StatusCode, body)
	}
	if body != "6789a" {
		t.Fatalf("Range GET body=%q want %q", body, "6789a")
	}
	if len(prov.openCalls) != 1 || prov.openCalls[0].offset != 6 {
		t.Fatalf("expected Open offset=6, got %+v", prov.openCalls)
	}
}

func TestWriteOperationsAndCacheInvalidation(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	prov := newMockProvider()
	prov.seedDir("/lewis/home/linran/notes")

	srv, _ := newSingleTenantTestServer(t, prov, 30*time.Second, clock)
	defer srv.Close()
	client := srv.Client()

	base := srv.URL + "/dav/main/lewis/notes"

	// 连续两次 PROPFIND 应命中缓存，只调用一次 List。
	_, _ = doDAV(t, client, "PROPFIND", base+"/", "", map[string]string{"Depth": "1"})
	_, _ = doDAV(t, client, "PROPFIND", base+"/", "", map[string]string{"Depth": "1"})
	if prov.listCalls != 1 {
		t.Fatalf("expected 1 List call due to cache, got %d", prov.listCalls)
	}

	// MKCOL 应失效缓存。
	resp, _ := doDAV(t, client, "MKCOL", base+"/sub", "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("MKCOL status=%d", resp.StatusCode)
	}
	_, body := doDAV(t, client, "PROPFIND", base+"/", "", map[string]string{"Depth": "1"})
	if !strings.Contains(body, "sub") || prov.listCalls != 2 {
		t.Fatalf("expected cache invalidated after MKCOL (listCalls=%d)", prov.listCalls)
	}

	// PUT 上传文件后应可立即读取且缓存失效。
	resp, _ = doDAV(t, client, "PUT", base+"/sub/a.txt", "alpha-content", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT status=%d", resp.StatusCode)
	}
	resp, body = doDAV(t, client, "GET", base+"/sub/a.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "alpha-content" {
		t.Fatalf("GET after PUT status=%d body=%q", resp.StatusCode, body)
	}

	// 同租户 COPY 应走服务端直拷，并遵守 Overwrite=F。
	resp, _ = doDAV(t, client, "COPY", base+"/sub/a.txt", "", map[string]string{
		"Destination": base + "/sub/b.txt",
	})
	if resp.StatusCode != http.StatusCreated || prov.copyCalls != 1 {
		t.Fatalf("COPY status=%d copyCalls=%d", resp.StatusCode, prov.copyCalls)
	}
	resp, _ = doDAV(t, client, "COPY", base+"/sub/a.txt", "", map[string]string{
		"Destination": base + "/sub/b.txt",
		"Overwrite":   "F",
	})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("COPY Overwrite=F expected 412, got %d", resp.StatusCode)
	}

	// 同租户 MOVE 重命名文件。
	resp, _ = doDAV(t, client, "MOVE", base+"/sub/b.txt", "", map[string]string{
		"Destination": base + "/sub/c.txt",
	})
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		t.Fatalf("MOVE status=%d", resp.StatusCode)
	}
	resp, body = doDAV(t, client, "GET", base+"/sub/c.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "alpha-content" {
		t.Fatalf("GET after MOVE status=%d body=%q", resp.StatusCode, body)
	}

	// DELETE 删除文件。
	resp, _ = doDAV(t, client, "DELETE", base+"/sub/c.txt", "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status=%d", resp.StatusCode)
	}
	resp, _ = doDAV(t, client, "GET", base+"/sub/c.txt", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after DELETE expected 404, got %d", resp.StatusCode)
	}

	// 推进时钟越过 TTL 后，缓存应自动失效。
	beforeCalls := prov.listCalls
	_, _ = doDAV(t, client, "PROPFIND", base+"/sub/", "", map[string]string{"Depth": "1"})
	_, _ = doDAV(t, client, "PROPFIND", base+"/sub/", "", map[string]string{"Depth": "1"})
	if prov.listCalls != beforeCalls+1 {
		t.Fatalf("expected 1 list call before TTL expiry, got %d", prov.listCalls-beforeCalls)
	}
	now = now.Add(31 * time.Second)
	_, _ = doDAV(t, client, "PROPFIND", base+"/sub/", "", map[string]string{"Depth": "1"})
	if prov.listCalls != beforeCalls+2 {
		t.Fatalf("expected cache expiry after TTL, listCalls=%d", prov.listCalls)
	}
}

func TestMultiTenantRoutingIsolationAndSecurity(t *testing.T) {
	mainProv := newMockProvider()
	workProv := newMockProvider()
	mainProv.seedFile("/skye/main-notes/a.txt", []byte("main-secret"))
	workProv.seedFile("/skye/work-notes/a.txt", []byte("work-secret"))

	mainFS, err := NewTenantFS("main", mainProv, "skye", []DirMount{
		{Name: "notes", RemotePath: "/skye/main-notes"},
	}, WithCacheTTL(30*time.Second))
	if err != nil {
		t.Fatalf("NewTenantFS main: %v", err)
	}
	workFS, err := NewTenantFS("work", workProv, "skye", []DirMount{
		{Name: "notes", RemotePath: "/skye/work-notes"},
	}, WithCacheTTL(30*time.Second))
	if err != nil {
		t.Fatalf("NewTenantFS work: %v", err)
	}

	mfs, err := NewMultiFS(map[string]*FS{
		"work": workFS,
		"main": mainFS,
	}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// 1. 根路径 PROPFIND /dav/ 按字典序列举全部租户（main 在 work 之前）。
	resp, body := doDAV(t, client, "PROPFIND", srv.URL+"/dav/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/ status=%d body=%s", resp.StatusCode, body)
	}
	mainIdx := strings.Index(body, "/dav/main/")
	workIdx := strings.Index(body, "/dav/work/")
	if mainIdx < 0 || workIdx < 0 || mainIdx >= workIdx {
		t.Fatalf("expected sorted /dav/main/ before /dav/work/, got:\n%s", body)
	}

	// 2. 各租户同名挂载 notes 路由至各自独立的底层 Provider。
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/notes/a.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "main-secret" {
		t.Fatalf("main GET status=%d body=%q", resp.StatusCode, body)
	}
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/work/skye/notes/a.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "work-secret" {
		t.Fatalf("work GET status=%d body=%q", resp.StatusCode, body)
	}

	// 3. 未知租户必须返回 os.ErrNotExist（GET/PROPFIND/DELETE -> 404，MKCOL 缺父目录按 RFC 4918 -> 409）。
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{"GET", "/dav/ghost/skye/notes/a.txt", http.StatusNotFound},
		{"PROPFIND", "/dav/ghost/", http.StatusNotFound},
		{"DELETE", "/dav/ghost/skye/notes/a.txt", http.StatusNotFound},
		{"MKCOL", "/dav/ghost/skye/notes/sub", http.StatusConflict},
	} {
		resp, _ = doDAV(t, client, tc.method, srv.URL+tc.path, "", map[string]string{"Depth": "1"})
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s status=%d want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if err := mfs.Mkdir(context.Background(), "/ghost/skye/notes/sub", 0o755); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Mkdir unknown tenant err=%v want os.ErrNotExist", err)
	}

	// 4. 根路径 / 与租户根 /<tenant> 禁止任何写操作（MKCOL/PUT/DELETE/MOVE -> 403 或 405）。
	ctx := context.Background()
	if err := mfs.Mkdir(ctx, "/", 0o755); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Mkdir / err=%v want os.ErrPermission", err)
	}
	if err := mfs.Mkdir(ctx, "/main", 0o755); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Mkdir /main err=%v want os.ErrPermission", err)
	}
	if err := mfs.Mkdir(ctx, "/newtenant", 0o755); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Mkdir /newtenant err=%v want os.ErrPermission", err)
	}
	if _, err := mfs.OpenFile(ctx, "/", os.O_CREATE|os.O_WRONLY, 0o644); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("OpenFile write / err=%v want os.ErrPermission", err)
	}
	if _, err := mfs.OpenFile(ctx, "/main", os.O_RDWR, 0o644); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("OpenFile write /main err=%v want os.ErrPermission", err)
	}
	if err := mfs.RemoveAll(ctx, "/"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RemoveAll / err=%v want os.ErrPermission", err)
	}
	if err := mfs.RemoveAll(ctx, "/main"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RemoveAll /main err=%v want os.ErrPermission", err)
	}
	resp, _ = doDAV(t, client, "DELETE", srv.URL+"/dav/main", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("DELETE /dav/main status=%d want 405 or 403", resp.StatusCode)
	}

	// 5. 跨租户 COPY 与 MOVE 必须显式返回 403 Forbidden，且不能触发底层复制/打开。
	resp, _ = doDAV(t, client, "COPY", srv.URL+"/dav/main/skye/notes/a.txt", "", map[string]string{
		"Destination": srv.URL + "/dav/work/skye/notes/copied.txt",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant COPY status=%d want 403", resp.StatusCode)
	}
	if mainProv.copyCalls != 0 || workProv.copyCalls != 0 {
		t.Fatalf("cross-tenant COPY must not invoke provider.Copy (main=%d work=%d)", mainProv.copyCalls, workProv.copyCalls)
	}

	resp, _ = doDAV(t, client, "MOVE", srv.URL+"/dav/main/skye/notes/a.txt", "", map[string]string{
		"Destination": srv.URL + "/dav/work/skye/notes/moved.txt",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant MOVE status=%d want 403", resp.StatusCode)
	}
	if err := mfs.Rename(ctx, "/main/skye/notes/a.txt", "/work/skye/notes/moved.txt"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("cross-tenant Rename err=%v want os.ErrPermission", err)
	}

	// 6. 同租户 COPY 正常走服务端直拷，且不影响另一租户。
	resp, _ = doDAV(t, client, "COPY", srv.URL+"/dav/main/skye/notes/a.txt", "", map[string]string{
		"Destination": srv.URL + "/dav/main/skye/notes/b.txt",
	})
	if resp.StatusCode != http.StatusCreated || mainProv.copyCalls != 1 {
		t.Fatalf("same-tenant COPY status=%d copyCalls=%d", resp.StatusCode, mainProv.copyCalls)
	}
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/notes/b.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "main-secret" {
		t.Fatalf("GET same-tenant copied file status=%d body=%q", resp.StatusCode, body)
	}

	// 7. InvalidateCache(tenant, path) 仅失效目标租户缓存，不影响其他租户缓存命中。
	_, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/skye/notes/", "", map[string]string{"Depth": "1"})
	_, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/work/skye/notes/", "", map[string]string{"Depth": "1"})
	mainBefore := mainProv.listCalls
	workBefore := workProv.listCalls

	mfs.InvalidateCache("main", "/skye/main-notes/a.txt")

	_, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/skye/notes/", "", map[string]string{"Depth": "1"})
	_, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/work/skye/notes/", "", map[string]string{"Depth": "1"})
	if mainProv.listCalls != mainBefore+1 {
		t.Fatalf("expected main listCalls to increment after InvalidateCache, got %d -> %d", mainBefore, mainProv.listCalls)
	}
	if workProv.listCalls != workBefore {
		t.Fatalf("expected work cache to remain warm, got listCalls %d -> %d", workBefore, workProv.listCalls)
	}
}

func TestNewTenantFSAndMultiFS_ValidationErrors(t *testing.T) {
	prov := newMockProvider()

	if _, err := NewTenantFS("", prov, "mac", nil); err == nil {
		t.Fatalf("expected error for empty tenant")
	}
	if _, err := NewTenantFS("bad/name", prov, "mac", nil); err == nil {
		t.Fatalf("expected error for invalid tenant name")
	}
	if _, err := NewTenantFS("main", nil, "mac", nil); err == nil {
		t.Fatalf("expected error for nil provider")
	}
	if _, err := NewTenantFS("main", prov, "mac", []DirMount{
		{Name: "docs", RemotePath: "/box/one"},
		{Name: "docs", RemotePath: "/box/two"},
	}); err == nil || !strings.Contains(err.Error(), "duplicate mount name") {
		t.Fatalf("expected duplicate mount name error, got %v", err)
	}

	if _, err := NewMultiFS(nil, nil); err == nil {
		t.Fatalf("expected error for empty tenants map")
	}
	mainFS, err := NewTenantFS("main", prov, "mac", nil)
	if err != nil {
		t.Fatalf("NewTenantFS: %v", err)
	}
	if _, err := NewMultiFS(map[string]*FS{"other": mainFS}, nil); err == nil {
		t.Fatalf("expected error for mismatched tenant key")
	}
	if _, err := NewMultiFS(map[string]*FS{"main": nil}, nil); err == nil {
		t.Fatalf("expected error for nil tenant fs")
	}
}

type listNotFoundProvider struct {
	*mockProvider
}

func (p *listNotFoundProvider) Stat(_ context.Context, remotePath string) (*provider.Entry, error) {
	cp := cleanPOSIX(remotePath)
	if cp == "/" || cp == "/raw" || cp == "/lewis/home/linran/notes" {
		return &provider.Entry{
			Name:    path.Base(cp),
			Path:    cp,
			IsDir:   true,
			ModTime: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
		}, nil
	}
	return p.mockProvider.Stat(context.Background(), remotePath)
}

func (p *listNotFoundProvider) List(_ context.Context, _ string) ([]provider.Entry, error) {
	return nil, provider.ErrNotFound
}

func TestReaddirNotFoundTreatedAsEmptyDir(t *testing.T) {
	baseProv := newMockProvider()
	prov := &listNotFoundProvider{mockProvider: baseProv}
	mounts := []DirMount{
		{Name: "notes", RemotePath: "/lewis/home/linran/notes"},
	}

	tfs, err := NewTenantFS("main", prov, "lewis", mounts)
	if err != nil {
		t.Fatalf("NewTenantFS failed: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS failed: %v", err)
	}

	// 直接校验 davReadFile.Readdir(0) 返回空切片而非 os.ErrNotExist。
	ctx := context.Background()
	f, err := mfs.OpenFile(ctx, "/main/lewis/notes", 0, 0)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	defer f.Close()

	infos, err := f.Readdir(0)
	if err != nil {
		t.Fatalf("Readdir(0) unexpected error: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("expected empty slice, got %d items", len(infos))
	}

	// 通过真实 WebDAV HTTP PROPFIND 验证 207 响应正常，且无 superfluous response.WriteHeader 告警。
	var errLog bytes.Buffer
	handler := NewMultiHandler("/dav", mfs, nil)
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(&errLog, "", 0)
	srv.Start()
	defer srv.Close()

	client := srv.Client()
	for _, target := range []string{"/dav/main/lewis/notes/", "/dav/main/raw/", "/dav/main/", "/dav/"} {
		resp, body := doDAV(t, client, "PROPFIND", srv.URL+target, "", map[string]string{"Depth": "1"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND %s status=%d body=%s", target, resp.StatusCode, body)
		}
	}
	if strings.Contains(errLog.String(), "superfluous response.WriteHeader") {
		t.Fatalf("unexpected WriteHeader warning in server log:\n%s", errLog.String())
	}
}

func TestVirtualHostHidesPhysicalPathsAndRootMergesHosts(t *testing.T) {
	prov := newMockProvider()
	prov.seedFile("/skye/vol1/nas/backup.tar", []byte("tar-bytes"))
	prov.seedFile("/skye/home/linran/note.txt", []byte("remote-note"))
	prov.seedFile("/skye/docs/shadow.txt", []byte("shadow"))
	prov.seedFile("/custom/docs/real.txt", []byte("alias-wins"))
	prov.seedFile("/lewis/share/other.txt", []byte("from-lewis"))

	mounts := []DirMount{
		{Name: "nas-001", RemotePath: "/skye/vol1/nas"},
		{Name: "docs", RemotePath: "/custom/docs"},
	}

	tfs, err := NewTenantFS("main", prov, "skye", mounts, WithCacheTTL(DefaultCacheTTL))
	if err != nil {
		t.Fatalf("NewTenantFS failed: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS failed: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// 1. /dav/main/ 合并展示当前主机 skye 与云端已有主机/目录（lewis、custom），且 skye 仅出现一次。
	resp, body := doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/main/ status=%d body=%s", resp.StatusCode, body)
	}
	for _, want := range []string{"/dav/main/skye/", "/dav/main/lewis/", "/dav/main/custom/"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %s in /dav/main/ propfind, got:\n%s", want, body)
		}
	}
	if cnt := strings.Count(body, "<D:href>/dav/main/skye/</D:href>"); cnt != 1 {
		t.Fatalf("expected /dav/main/skye/ exactly once in tenant propfind, got count=%d\n%s", cnt, body)
	}

	// 2. /dav/main/skye/ 仅展示已配置的挂载别名（docs、nas-001），不暴露云端真实子目录 home。
	resp, body = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/skye/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /dav/main/skye/ status=%d body=%s", resp.StatusCode, body)
	}
	for _, want := range []string{"/dav/main/skye/nas-001/", "/dav/main/skye/docs/"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %s in /dav/main/skye/ propfind, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/dav/main/skye/home") {
		t.Fatalf("did not expect unconfigured physical subdir home in /dav/main/skye/, got:\n%s", body)
	}

	// 3. 访问 /main/{hostname}/home/... 等未配置真实路径必须返回 os.ErrNotExist / HTTP 404。
	if _, statErr := mfs.Stat(context.Background(), "/main/skye/home/linran/note.txt"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for unconfigured physical path, got %v", statErr)
	}
	resp, _ = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/home/linran/note.txt", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for GET /dav/main/skye/home/linran/note.txt, got %d", resp.StatusCode)
	}
	resp, _ = doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/skye/home/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for PROPFIND /dav/main/skye/home/, got %d", resp.StatusCode)
	}

	// 4. 已配置别名路径正常路由并屏蔽同名真实目录。
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/nas-001/backup.tar", "", nil)
	if resp.StatusCode != http.StatusOK || body != "tar-bytes" {
		t.Fatalf("alias GET /dav/main/skye/nas-001/backup.tar status=%d body=%q", resp.StatusCode, body)
	}
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/docs/real.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "alias-wins" {
		t.Fatalf("alias precedence GET status=%d body=%q", resp.StatusCode, body)
	}
	resp, _ = doDAV(t, client, "GET", srv.URL+"/dav/main/skye/docs/shadow.txt", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for shadowed /main/skye/docs/shadow.txt, got %d", resp.StatusCode)
	}

	// 5. 其他主机路径 /dav/main/lewis/share/other.txt 仍可透传读取。
	resp, body = doDAV(t, client, "GET", srv.URL+"/dav/main/lewis/share/other.txt", "", nil)
	if resp.StatusCode != http.StatusOK || body != "from-lewis" {
		t.Fatalf("other host GET status=%d body=%q", resp.StatusCode, body)
	}
}

type failingListProvider struct {
	*mockProvider
	failErr error
}

func (p *failingListProvider) List(_ context.Context, _ string) ([]provider.Entry, error) {
	return nil, p.failErr
}

func TestVirtualDirectoryListPropagatesNonNotFoundError(t *testing.T) {
	baseProv := newMockProvider()
	prov := &failingListProvider{
		mockProvider: baseProv,
		failErr:      errors.New("upstream list error"),
	}
	mounts := []DirMount{
		{Name: "nas-001", RemotePath: "/skye/vol1/nas"},
	}

	tfs, err := NewTenantFS("main", prov, "skye", mounts)
	if err != nil {
		t.Fatalf("NewTenantFS failed: %v", err)
	}
	mfs, err := NewMultiFS(map[string]*FS{"main": tfs}, nil)
	if err != nil {
		t.Fatalf("NewMultiFS failed: %v", err)
	}
	srv := httptest.NewServer(NewMultiHandler("/dav", mfs, nil))
	defer srv.Close()
	client := srv.Client()

	// /dav/main/ 合并列举云端根目录遇到非 ErrNotFound 错误时必须向上透传 5xx。
	resp, _ := doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode < 500 {
		t.Fatalf("expected 5xx when List fails on /dav/main/, got %d", resp.StatusCode)
	}

	// /dav/main/skye/ 仅返回虚拟别名视图而不列举底层物理目录，应保持 207 Multi-Status。
	resp, body := doDAV(t, client, "PROPFIND", srv.URL+"/dav/main/skye/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus || !strings.Contains(body, "/dav/main/skye/nas-001/") {
		t.Fatalf("expected 207 with alias nas-001 on /dav/main/skye/, got status=%d body=%s", resp.StatusCode, body)
	}
}
