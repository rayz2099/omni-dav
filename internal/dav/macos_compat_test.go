package dav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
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
