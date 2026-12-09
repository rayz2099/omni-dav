package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/provider"
)

func TestReadCacheHitMissAndRangeViaWebDAV(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	rc, err := NewReadCache(cacheDir, 10, 4, nil)
	if err != nil {
		t.Fatalf("NewReadCache: %v", err)
	}

	prov := newMockProvider()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16KB
	prov.seedFile("/photos/IMG_001.jpg", payload)

	tfs, err := NewTenantFS("main", prov, "mac", nil, WithReadCache(rc))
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

	// 1. 首次 Range 读取应触发 1 次全量回源落盘，并返回准确分片内容。
	resp, body := doDAV(t, client, "GET", srv.URL+"/dav/main/photos/IMG_001.jpg", "", map[string]string{
		"Range": "bytes=100-199",
	})
	if resp.StatusCode != http.StatusPartialContent || body != string(payload[100:200]) {
		t.Fatalf("first range GET status=%d len=%d", resp.StatusCode, len(body))
	}

	// 2. 再次全量 GET 与另一段 Range 读取应全部命中本地磁盘缓存，不再增加 prov.openCalls。
	resp, fullBody := doDAV(t, client, "GET", srv.URL+"/dav/main/photos/IMG_001.jpg", "", nil)
	if resp.StatusCode != http.StatusOK || fullBody != string(payload) {
		t.Fatalf("cached full GET status=%d len=%d", resp.StatusCode, len(fullBody))
	}
	resp, range2 := doDAV(t, client, "GET", srv.URL+"/dav/main/photos/IMG_001.jpg", "", map[string]string{
		"Range": "bytes=1000-1049",
	})
	if resp.StatusCode != http.StatusPartialContent || range2 != string(payload[1000:1050]) {
		t.Fatalf("cached second range GET status=%d len=%d", resp.StatusCode, len(range2))
	}

	prov.mu.Lock()
	opens := len(prov.openCalls)
	prov.mu.Unlock()
	if opens != 1 {
		t.Fatalf("expected exactly 1 provider Open call across cached reads, got %d", opens)
	}
}

func TestReadCacheSingleflightDeduplication(t *testing.T) {
	rc, err := NewReadCache(t.TempDir(), 10, 4, nil)
	if err != nil {
		t.Fatalf("NewReadCache: %v", err)
	}

	payload := bytes.Repeat([]byte("A"), 32*1024)
	entry := provider.Entry{
		Name:    "photo.jpg",
		Path:    "/photo.jpg",
		Size:    int64(len(payload)),
		ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		ETag:    "v1",
	}

	var fetches atomic.Int32
	gate := make(chan struct{})
	const workers = 10
	var wg sync.WaitGroup
	var ready atomic.Int32

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, cached, openErr := rc.Open(context.Background(), "main", "/photo.jpg", entry, func(_ context.Context) (io.ReadCloser, error) {
				fetches.Add(1)
				<-gate
				return io.NopCloser(bytes.NewReader(payload)), nil
			})
			if openErr != nil {
				t.Errorf("Open failed: %v", openErr)
				return
			}
			if !cached || f == nil {
				t.Errorf("expected cached=true and non-nil file, got cached=%v file=%v", cached, f)
				return
			}
			got, readErr := io.ReadAll(f)
			_ = f.Close()
			if readErr != nil || !bytes.Equal(got, payload) {
				t.Errorf("read mismatch: err=%v len=%d", readErr, len(got))
				return
			}
			ready.Add(1)
		}()
	}

	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if fetches.Load() != 1 {
		t.Fatalf("expected singleflight to deduplicate into 1 fetch, got %d", fetches.Load())
	}
	if ready.Load() != workers {
		t.Fatalf("expected all %d concurrent readers to succeed, got %d", workers, ready.Load())
	}
}

func TestReadCacheBypassLargeFileAndErrorsAndPartialRejection(t *testing.T) {
	cacheDir := t.TempDir()
	rc, err := NewReadCache(cacheDir, 2, 1, nil) // maxFileBytes = 1MB
	if err != nil {
		t.Fatalf("NewReadCache: %v", err)
	}

	// 1. 超过 maxFileBytes 的大文件直接绕过缓存（cached=false, err=nil）。
	bigEntry := provider.Entry{
		Name:    "video.mp4",
		Path:    "/video.mp4",
		Size:    2 * 1024 * 1024,
		ModTime: time.Now().UTC(),
	}
	fetched := false
	f, cached, openErr := rc.Open(context.Background(), "main", "/video.mp4", bigEntry, func(_ context.Context) (io.ReadCloser, error) {
		fetched = true
		return nil, errors.New("should not fetch")
	})
	if openErr != nil || cached || f != nil || fetched {
		t.Fatalf("expected bypass for oversized file, got f=%v cached=%v err=%v fetched=%v", f, cached, openErr, fetched)
	}

	// 2. 上游返回错误时必须显式透传，绝不静默降级。
	smallEntry := provider.Entry{
		Name:    "broken.jpg",
		Path:    "/broken.jpg",
		Size:    100,
		ModTime: time.Now().UTC(),
	}
	wantErr := errors.New("upstream 403")
	if _, _, err := rc.Open(context.Background(), "main", "/broken.jpg", smallEntry, func(_ context.Context) (io.ReadCloser, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}

	// 3. 截断流（读取字节少于 entry.Size）必须报错且不得留下缓存文件。
	if _, _, err := rc.Open(context.Background(), "main", "/broken.jpg", smallEntry, func(_ context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("only-10-by"))), nil
	}); err == nil {
		t.Fatal("expected error for short download, got nil")
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty cache dir after rejected fetches, got %d files", len(entries))
	}
}

func TestReadCacheLRUEvictionPersistenceAndInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	cacheDir := t.TempDir()
	// 总预算 1MB，每个文件 400KB：写入 3 个文件会超过 1MB，触发最久未访问淘汰。
	rc, err := NewReadCache(cacheDir, 1, 1, nil, WithReadCacheClock(clock))
	if err != nil {
		t.Fatalf("NewReadCache: %v", err)
	}

	const fileSize = 400 * 1024
	makeEntry := func(name, etag string) provider.Entry {
		return provider.Entry{
			Name:    name,
			Path:    "/" + name,
			Size:    fileSize,
			ModTime: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
			ETag:    etag,
		}
	}
	writeOne := func(r *ReadCache, name, etag string, b byte) {
		e := makeEntry(name, etag)
		data := bytes.Repeat([]byte{b}, fileSize)
		f, cached, openErr := r.Open(context.Background(), "main", "/"+name, e, func(_ context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		})
		if openErr != nil || !cached || f == nil {
			t.Fatalf("Open(%s) failed: cached=%v err=%v", name, cached, openErr)
		}
		_ = f.Close()
	}

	writeOne(rc, "a.jpg", "e1", 'A')
	now = now.Add(time.Minute)
	writeOne(rc, "b.jpg", "e1", 'B')

	// 再次访问 a.jpg 使其成为最新访问，随后写入 c.jpg 应淘汰 b.jpg 而保留 a.jpg。
	now = now.Add(time.Minute)
	fA, cachedA, errA := rc.Open(context.Background(), "main", "/a.jpg", makeEntry("a.jpg", "e1"), func(_ context.Context) (io.ReadCloser, error) {
		return nil, errors.New("a.jpg should hit cache")
	})
	if errA != nil || !cachedA || fA == nil {
		t.Fatalf("reopen a.jpg failed: cached=%v err=%v", cachedA, errA)
	}
	_ = fA.Close()

	now = now.Add(time.Minute)
	writeOne(rc, "c.jpg", "e1", 'C')

	keyA := rc.CacheKey("main", "/a.jpg", makeEntry("a.jpg", "e1"))
	keyB := rc.CacheKey("main", "/b.jpg", makeEntry("b.jpg", "e1"))
	keyC := rc.CacheKey("main", "/c.jpg", makeEntry("c.jpg", "e1"))
	if _, err := os.Stat(filepath.Join(cacheDir, keyB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected b.jpg (%s) to be evicted, stat err=%v", keyB, err)
	}
	for _, k := range []string{keyA, keyC} {
		if _, err := os.Stat(filepath.Join(cacheDir, k)); err != nil {
			t.Fatalf("expected %s to remain cached, stat err=%v", k, err)
		}
	}

	// 写入残留 .tmp 文件后重建 ReadCache，应清理 .tmp 并完整保留已提交缓存命中。
	staleTmp := filepath.Join(cacheDir, "fill-leftover.tmp")
	if err := os.WriteFile(staleTmp, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	rc2, err := NewReadCache(cacheDir, 1, 1, nil, WithReadCacheClock(clock))
	if err != nil {
		t.Fatalf("recreate NewReadCache: %v", err)
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected leftover tmp file to be cleaned on startup, stat err=%v", err)
	}

	fA2, cachedA2, errA2 := rc2.Open(context.Background(), "main", "/a.jpg", makeEntry("a.jpg", "e1"), func(_ context.Context) (io.ReadCloser, error) {
		return nil, errors.New("a.jpg should hit persisted cache after restart")
	})
	if errA2 != nil || !cachedA2 || fA2 == nil {
		t.Fatalf("persisted a.jpg hit failed: cached=%v err=%v", cachedA2, errA2)
	}
	_ = fA2.Close()

	// ETag/ModTime 变化后缓存键改变，必须重新拉取新版本内容。
	var refetched bool
	updated := makeEntry("a.jpg", "e2")
	newData := bytes.Repeat([]byte{'Z'}, fileSize)
	fUpdated, cachedUpd, errUpd := rc2.Open(context.Background(), "main", "/a.jpg", updated, func(_ context.Context) (io.ReadCloser, error) {
		refetched = true
		return io.NopCloser(bytes.NewReader(newData)), nil
	})
	if errUpd != nil || !cachedUpd || !refetched {
		t.Fatalf("expected refetch on ETag change: cached=%v refetched=%v err=%v", cachedUpd, refetched, errUpd)
	}
	got, _ := io.ReadAll(fUpdated)
	_ = fUpdated.Close()
	if !bytes.Equal(got, newData) {
		t.Fatalf("updated content mismatch (len=%d)", len(got))
	}

	// 校验非法参数保护。
	if _, err := NewReadCache("", 10, 4, nil); err == nil {
		t.Fatal("expected error for empty cache dir")
	}
	if _, err := NewReadCache(t.TempDir(), 4, 8, nil); err == nil {
		t.Fatal(fmt.Sprintf("expected error when maxFileSizeMB > maxSizeMB"))
	}
}
