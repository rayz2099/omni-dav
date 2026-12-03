package syncer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/cryptox"
	"omni-dav/internal/provider"
)

type memRemoteItem struct {
	data    []byte
	isDir   bool
	modTime time.Time
}

type mockSyncProvider struct {
	mu       sync.Mutex
	items    map[string]*memRemoteItem
	putCalls []string
	removals []string
}

func newMockSyncProvider() *mockSyncProvider {
	return &mockSyncProvider{
		items: map[string]*memRemoteItem{
			"/": {isDir: true, modTime: time.Now().UTC()},
		},
	}
}

func (m *mockSyncProvider) Name() string { return "mock" }

func (m *mockSyncProvider) ensureDirLocked(p string) {
	p = path.Clean("/" + strings.TrimLeft(p, "/"))
	if p == "/" {
		return
	}
	cur := ""
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		cur += "/" + seg
		if _, ok := m.items[cur]; !ok {
			m.items[cur] = &memRemoteItem{isDir: true, modTime: time.Now().UTC()}
		}
	}
}

func (m *mockSyncProvider) Stat(_ context.Context, p string) (*provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := path.Clean("/" + strings.TrimLeft(p, "/"))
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

func (m *mockSyncProvider) List(_ context.Context, dirPath string) ([]provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := path.Clean("/" + strings.TrimLeft(dirPath, "/"))
	it, ok := m.items[cp]
	if !ok {
		return nil, provider.ErrNotFound
	}
	if !it.isDir {
		return nil, errors.New("not a dir")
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

func (m *mockSyncProvider) Open(_ context.Context, p string, offset, length int64) (io.ReadCloser, *provider.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := path.Clean("/" + strings.TrimLeft(p, "/"))
	it, ok := m.items[cp]
	if !ok {
		return nil, nil, provider.ErrNotFound
	}
	slice := append([]byte(nil), it.data[offset:]...)
	return io.NopCloser(bytes.NewReader(slice)), &provider.Entry{
		Name: path.Base(cp), Path: cp, Size: int64(len(it.data)), ModTime: it.modTime,
	}, nil
}

func (m *mockSyncProvider) Put(_ context.Context, p string, r io.Reader, size int64, mtime time.Time) (*provider.Entry, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := path.Clean("/" + strings.TrimLeft(p, "/"))
	m.ensureDirLocked(path.Dir(cp))
	if mtime.IsZero() {
		mtime = time.Now().UTC()
	}
	m.items[cp] = &memRemoteItem{data: data, isDir: false, modTime: mtime}
	m.putCalls = append(m.putCalls, cp)
	return &provider.Entry{
		Name:    path.Base(cp),
		Path:    cp,
		Size:    int64(len(data)),
		ModTime: mtime,
	}, nil
}

func (m *mockSyncProvider) Mkdir(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureDirLocked(p)
	return nil
}

func (m *mockSyncProvider) Remove(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removals = append(m.removals, p)
	delete(m.items, p)
	return nil
}

func (m *mockSyncProvider) Move(context.Context, string, string) error {
	return provider.ErrNotSupported
}

func (m *mockSyncProvider) Copy(context.Context, string, string) error {
	return provider.ErrNotSupported
}

func (m *mockSyncProvider) getPutCalls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.putCalls...)
}

func (m *mockSyncProvider) hasPath(p string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.items[p]
	return ok
}

func (m *mockSyncProvider) getData(p string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[p]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), it.data...), true
}

func boolPtr(v bool) *bool { return &v }

func TestMultiDirIncrementalExcludesAndEmptySkip(t *testing.T) {
	root := t.TempDir()
	dirNotes := filepath.Join(root, "notes")
	dirDocs := filepath.Join(root, "docs")
	_ = os.MkdirAll(filepath.Join(dirNotes, ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(dirNotes, "build"), 0o755)
	_ = os.MkdirAll(filepath.Join(dirNotes, ".hidden_dir"), 0o755)
	_ = os.MkdirAll(dirDocs, 0o755)

	_ = os.WriteFile(filepath.Join(dirNotes, "keep.md"), []byte("note v1"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, "empty.txt"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, "draft.tmp"), []byte("ignored"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, ".DS_Store"), []byte("ignored"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, ".secret"), []byte("ignored"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, ".git", "HEAD"), []byte("ignored"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, "build", "out.js"), []byte("ignored"), 0o600)
	_ = os.WriteFile(filepath.Join(dirNotes, ".hidden_dir", "a.txt"), []byte("ignored"), 0o600)
	_ = os.Symlink(filepath.Join(dirNotes, "keep.md"), filepath.Join(dirNotes, "link.md"))
	_ = os.WriteFile(filepath.Join(dirDocs, "guide.txt"), []byte("doc v1"), 0o600)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	prov := newMockSyncProvider()
	// 预先放入一个仅存在于远端的文件，验证 copy 语义绝不删除远端。
	prov.ensureDirLocked("/custom-docs")
	prov.items["/custom-docs/remote-only.txt"] = &memRemoteItem{data: []byte("stay"), modTime: time.Now().UTC()}

	statePath := filepath.Join(root, "state.json")
	st, err := NewStateStore(statePath)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	cfg := &config.Config{
		Server:    config.ServerConfig{Hostname: "lewis"},
		StatePath: statePath,
		Tenants:   map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{
				Tenant:     "main",
				Name:       "notes",
				LocalPath:  dirNotes,
				Excludes:   []string{"*.tmp", "build/**"},
				SkipHidden: boolPtr(true),
				Watch:      boolPtr(false),
				Interval:   "5m",
				Debounce:   "50ms",
			},
			{
				Tenant:     "main",
				Name:       "docs",
				LocalPath:  dirDocs,
				RemotePath: "/custom-docs",
				SkipHidden: boolPtr(true),
				Watch:      boolPtr(false),
				Interval:   "5m",
				Debounce:   "50ms",
			},
		},
	}

	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{Logger: logger})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}

	sum, err := s.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("first Push: %v", err)
	}
	if sum.Uploaded != 2 || sum.SkippedEmpty != 1 {
		t.Fatalf("unexpected first push summary: %+v", sum)
	}
	if !strings.Contains(logBuf.String(), "skipping 0-byte file") {
		t.Fatalf("expected warning log for 0-byte file, got: %s", logBuf.String())
	}

	expectedNoteRemote := cfg.ResolveDirRemotePath(cfg.Dirs[0]) + "/keep.md"
	if !prov.hasPath(expectedNoteRemote) || !prov.hasPath("/custom-docs/guide.txt") {
		t.Fatalf("missing uploaded files, putCalls=%v", prov.getPutCalls())
	}
	if prov.hasPath(cfg.ResolveDirRemotePath(cfg.Dirs[0]) + "/link.md") {
		t.Fatal("symlink must not be uploaded")
	}
	if !prov.hasPath("/custom-docs/remote-only.txt") || len(prov.removals) > 0 {
		t.Fatal("copy semantics must never delete remote files")
	}

	// 验证 state.json 落盘可重新加载且第二次 Push 全跳过。
	stReloaded, err := NewStateStore(statePath)
	if err != nil {
		t.Fatalf("reload StateStore: %v", err)
	}
	s2, err := New(cfg, provs, stReloaded, Options{Logger: logger})
	if err != nil {
		t.Fatalf("New syncer 2: %v", err)
	}
	sum2, err := s2.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("second Push: %v", err)
	}
	if sum2.Uploaded != 0 || sum2.SkippedUnchanged != 2 {
		t.Fatalf("expected 0 uploaded on unchanged second push, got %+v", sum2)
	}

	// 修改其中一个文件，仅重新上传修改项。
	time.Sleep(10 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(dirNotes, "keep.md"), []byte("note v2 updated"), 0o600)
	sum3, err := s2.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("third Push: %v", err)
	}
	if sum3.Uploaded != 1 || sum3.SkippedUnchanged != 1 {
		t.Fatalf("expected 1 uploaded after modification, got %+v", sum3)
	}

	// 验证 Check 与 ListPair。
	checks, err := s2.Check(context.Background(), "", "docs")
	if err != nil {
		t.Fatalf("Check docs: %v", err)
	}
	foundSynced := false
	foundRemoteOnly := false
	for _, c := range checks {
		if c.Tenant != "main" {
			t.Fatalf("expected tenant main on check item, got %+v", c)
		}
		if c.RelPath == "guide.txt" && c.Status == StatusSynced {
			foundSynced = true
		}
		if c.Status == StatusRemoteOnly && strings.HasSuffix(c.RemotePath, "remote-only.txt") {
			foundRemoteOnly = true
		}
	}
	if !foundSynced || !foundRemoteOnly {
		t.Fatalf("unexpected check items: %+v", checks)
	}

	listings, err := s2.ListPair(context.Background(), "", "notes")
	if err != nil || len(listings) != 1 || len(listings[0].LocalFiles) != 1 || listings[0].Tenant != "main" {
		t.Fatalf("unexpected ListPair result: %+v err=%v", listings, err)
	}
}

func TestSyncerEncPluginAndArchiveMode(t *testing.T) {
	keyB64 := cryptox.GenerateKey()
	key, err := cryptox.ParseKey(keyB64)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}

	root := t.TempDir()
	dirEnc := filepath.Join(root, "vault")
	dirArch := filepath.Join(root, "gitea")
	_ = os.MkdirAll(dirEnc, 0o755)
	_ = os.MkdirAll(dirArch, 0o755)
	_ = os.WriteFile(filepath.Join(dirEnc, "key.txt"), []byte("top-secret-value"), 0o600)
	_ = os.WriteFile(filepath.Join(dirArch, "app.ini"), []byte("server=1"), 0o600)

	prov := newMockSyncProvider()
	st, err := NewStateStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	cfg := &config.Config{
		Server:     config.ServerConfig{Hostname: "lewis"},
		Tenants:    map[string]config.TenantConfig{"main": {}},
		Encryption: config.EncryptionConfig{Key: keyB64},
		Dirs: []config.DirConfig{
			{
				Tenant:     "main",
				Name:       "vault",
				LocalPath:  dirEnc,
				RemotePath: "/vault",
				Plugins:    []string{"enc"},
				Interval:   "5m",
				Debounce:   "50ms",
			},
			{
				Tenant:     "main",
				Name:       "gitea",
				LocalPath:  dirArch,
				RemotePath: "/backups/gitea",
				Plugins:    []string{"archive+enc"},
				Interval:   "5m",
				Debounce:   "50ms",
			},
		},
	}

	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}
	sum, err := s.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("Push with enc: %v", err)
	}
	if sum.Uploaded != 2 {
		t.Fatalf("expected 2 uploaded items, got %+v", sum)
	}

	cipher, ok := prov.getData("/vault/key.txt.enc")
	if !ok {
		t.Fatalf("missing /vault/key.txt.enc, calls=%v", prov.getPutCalls())
	}
	var plain bytes.Buffer
	if err := cryptox.DecryptStream(&plain, bytes.NewReader(cipher), key); err != nil {
		t.Fatalf("DecryptStream: %v", err)
	}
	if plain.String() != "top-secret-value" {
		t.Fatalf("decrypted plaintext mismatch: %q", plain.String())
	}

	if !prov.hasPath("/backups/gitea/gitea.tar.gz.enc") {
		t.Fatalf("missing archive+enc upload, calls=%v", prov.getPutCalls())
	}

	// 密文体积必须可预测：头 16 字节 + 帧长 4 字节 + 密文 + 16 字节 tag。
	if int64(len(cipher)) != int64(len("top-secret-value"))+16+4+16 {
		t.Fatalf("unexpected ciphertext size %d", len(cipher))
	}

	// 第二次 Push 应命中 state.json 与树摘要全部跳过。
	sum2, err := s.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("second Push: %v", err)
	}
	if sum2.Uploaded != 0 || sum2.SkippedUnchanged != 2 {
		t.Fatalf("expected unchanged skip on second push, got %+v", sum2)
	}
}

func TestSyncerWatchDebounceAndNewSubdir(t *testing.T) {
	root := t.TempDir()
	watchDir := filepath.Join(root, "watched")
	_ = os.MkdirAll(watchDir, 0o755)
	_ = os.WriteFile(filepath.Join(watchDir, "init.txt"), []byte("init"), 0o600)

	prov := newMockSyncProvider()
	st, err := NewStateStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	uploadedCh := make(chan string, 16)
	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{
				Tenant:     "main",
				Name:       "watched",
				LocalPath:  watchDir,
				RemotePath: "/watched",
				SkipHidden: boolPtr(true),
				Watch:      boolPtr(true),
				Interval:   "1m",
				Debounce:   "80ms",
			},
		},
	}

	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{
		OnUploaded: func(tenant, remotePath string) {
			uploadedCh <- tenant + ":" + remotePath
		},
	})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Run(ctx)
	}()

	waitRemote := func(target string) {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case p := <-uploadedCh:
				if p == "main:"+target {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for upload of %s (calls=%v)", target, prov.getPutCalls())
			}
		}
	}

	waitRemote("/watched/init.txt")

	// 快速连续修改同一文件，验证防抖合并为少量上传。
	liveFile := filepath.Join(watchDir, "live.txt")
	_ = os.WriteFile(liveFile, []byte("v1"), 0o600)
	time.Sleep(20 * time.Millisecond)
	_ = os.WriteFile(liveFile, []byte("v2"), 0o600)
	time.Sleep(20 * time.Millisecond)
	_ = os.WriteFile(liveFile, []byte("v3-final"), 0o600)
	waitRemote("/watched/live.txt")

	data, ok := prov.getData("/watched/live.txt")
	if !ok || string(data) != "v3-final" {
		t.Fatalf("expected debounced final content, got ok=%v data=%q", ok, string(data))
	}

	// 新建子目录并写入文件，验证递归监听自动挂接。
	subDir := filepath.Join(watchDir, "nested")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(subDir, "deep.txt"), []byte("deep-ok"), 0o600)
	waitRemote("/watched/nested/deep.txt")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Run returned error on cancel: %v", err)
	}
}

func TestNewSyncer_InvalidExcludeGlob(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	prov := newMockSyncProvider()
	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	provs := map[string]provider.StorageProvider{"main": prov}
	for _, pat := range []string{"[bad", "sub/[bad", "a/**/[bad/*.txt"} {
		cfg := &config.Config{
			Server:  config.ServerConfig{Hostname: "host"},
			Tenants: map[string]config.TenantConfig{"main": {}},
			Dirs: []config.DirConfig{
				{
					Tenant:     "main",
					Name:       "src",
					LocalPath:  dir,
					RemotePath: "/src",
					Excludes:   []string{pat},
				},
			},
		}
		if _, err := New(cfg, provs, st, Options{}); err == nil {
			t.Fatalf("expected error for invalid exclude glob %q, got nil", pat)
		}
	}
}

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type hookedSyncProvider struct {
	*mockSyncProvider
	onPut func(ctx context.Context, p string) error
}

func (h *hookedSyncProvider) Put(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (*provider.Entry, error) {
	if h.onPut != nil {
		if err := h.onPut(ctx, p); err != nil {
			return nil, err
		}
	}
	return h.mockSyncProvider.Put(ctx, p, r, size, mtime)
}

func TestSyncer_SingleFileFailureContinuesRemainingFiles(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for name, content := range map[string]string{
		"a.txt":      "alpha",
		"b-fail.txt": "beta-fail",
		"c.txt":      "gamma",
	} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	var failMiddle atomic.Bool
	failMiddle.Store(true)
	prov := &hookedSyncProvider{
		mockSyncProvider: newMockSyncProvider(),
		onPut: func(_ context.Context, p string) error {
			if failMiddle.Load() && strings.HasSuffix(p, "/b-fail.txt") {
				return errors.New("simulated upload error")
			}
			return nil
		},
	}

	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	var logBuf safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "src", LocalPath: srcDir, RemotePath: "/box"},
		},
	}
	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{Logger: logger})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}

	sum, err := s.Push(context.Background(), "", "", false)
	if err == nil || !strings.Contains(err.Error(), "simulated upload error") {
		t.Fatalf("expected explicit upload error returned, got %v", err)
	}
	if sum.Uploaded != 2 {
		t.Fatalf("expected remaining 2 files uploaded despite middle failure, got %d", sum.Uploaded)
	}
	if _, ok := prov.getData("/box/a.txt"); !ok {
		t.Fatalf("expected /box/a.txt uploaded")
	}
	if _, ok := prov.getData("/box/c.txt"); !ok {
		t.Fatalf("expected /box/c.txt uploaded after b-fail.txt error")
	}
	if _, ok := prov.getData("/box/b-fail.txt"); ok {
		t.Fatalf("b-fail.txt should not be present on failed put")
	}

	logs := logBuf.String()
	for _, want := range []string{"sync regular file failed", "rel=b-fail.txt", "file synced", "rel=a.txt", "rel=c.txt"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected %q in logs:\n%s", want, logs)
		}
	}

	// 恢复后再次同步应仅补传失败文件，其余已记录状态文件跳过。
	failMiddle.Store(false)
	sum2, err := s.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("second Push unexpected error: %v", err)
	}
	if sum2.Uploaded != 1 || sum2.SkippedUnchanged != 2 {
		t.Fatalf("expected 1 uploaded + 2 skipped after recovery, got %+v", sum2)
	}
}

func TestSyncerRun_AsyncInitialSyncAndTransientErrorDoesNotExit(t *testing.T) {
	tmp := t.TempDir()
	d1 := filepath.Join(tmp, "d1")
	d2 := filepath.Join(tmp, "d2")
	d3 := filepath.Join(tmp, "d3")
	for _, dir := range []string{d1, d2, d3} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	_ = os.WriteFile(filepath.Join(d1, "one.txt"), []byte("111"), 0o600)
	_ = os.WriteFile(filepath.Join(d2, "two.txt"), []byte("222"), 0o600)
	_ = os.WriteFile(filepath.Join(d3, "three.txt"), []byte("333"), 0o600)

	var d1Attempt atomic.Int32
	d1FailedOnce := make(chan struct{})
	var d1CloseOnce sync.Once

	d2Started := make(chan struct{})
	var d2StartOnce sync.Once
	d2Release := make(chan struct{})

	prov := &hookedSyncProvider{
		mockSyncProvider: newMockSyncProvider(),
		onPut: func(ctx context.Context, p string) error {
			if p == "/d1/one.txt" && d1Attempt.Add(1) == 1 {
				d1CloseOnce.Do(func() { close(d1FailedOnce) })
				return errors.New("transient network error")
			}
			if p == "/d2/two.txt" {
				d2StartOnce.Do(func() { close(d2Started) })
				select {
				case <-d2Release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	var logBuf safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	uploadedCh := make(chan string, 16)

	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "d1", LocalPath: d1, RemotePath: "/d1", Watch: boolPtr(false), Interval: "50ms"},
			{Tenant: "main", Name: "d2", LocalPath: d2, RemotePath: "/d2", Watch: boolPtr(false), Interval: "1m"},
			{Tenant: "main", Name: "d3", LocalPath: d3, RemotePath: "/d3", Watch: boolPtr(false), Interval: "1m"},
		},
	}
	// 设置 QueueSize=1 故意触发初始入队溢出分支，验证溢出补扫与非阻塞异步启动。
	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{
		QueueSize: 1,
		Logger:    logger,
		OnUploaded: func(tenant, remotePath string) {
			uploadedCh <- tenant + ":" + remotePath
		},
	})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Run(ctx)
	}()

	// 先等待 d2 进入阻塞上传，避免 worker select 先选中 overflowNotify 执行 d2 时死等 d1 导致测试时序死锁。
	select {
	case <-d2Started:
	case e := <-errCh:
		t.Fatalf("Run exited unexpectedly while d2 pending: %v", e)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for d2 async initial upload")
	}

	// d2 阻塞期间（无论 d1 是否已发生首轮瞬时失败），Run 必须保持存活而不退出。
	select {
	case e := <-errCh:
		t.Fatalf("Run must remain alive across transient sync failures: %v", e)
	case <-time.After(60 * time.Millisecond):
	}

	close(d2Release)

	seen := map[string]bool{}
	deadline := time.After(4 * time.Second)
	for len(seen) < 3 {
		select {
		case p := <-uploadedCh:
			seen[p] = true
		case e := <-errCh:
			t.Fatalf("Run exited unexpectedly before all dirs synced: %v", e)
		case <-deadline:
			t.Fatalf("timed out waiting for all async initial uploads, got %v", seen)
		}
	}

	select {
	case <-d1FailedOnce:
	case <-time.After(time.Second):
		t.Fatalf("expected d1 first attempt to fail transiently before succeeding")
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Run returned error on cancel: %v", err)
	}
	if !strings.Contains(logBuf.String(), "background dir sync failed") {
		t.Fatalf("expected transient error logged explicitly:\n%s", logBuf.String())
	}
}

func TestNewSyncer_MissingProviderFailsFast(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "docs")
	_ = os.MkdirAll(dir, 0o755)
	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	prov := newMockSyncProvider()

	cases := []struct {
		name  string
		cfg   *config.Config
		provs map[string]provider.StorageProvider
	}{
		{
			name:  "empty providers map",
			cfg:   &config.Config{Tenants: map[string]config.TenantConfig{"main": {}}},
			provs: map[string]provider.StorageProvider{},
		},
		{
			name: "empty dir tenant",
			cfg: &config.Config{
				Tenants: map[string]config.TenantConfig{"main": {}},
				Dirs:    []config.DirConfig{{Name: "docs", LocalPath: dir}},
			},
			provs: map[string]provider.StorageProvider{"main": prov},
		},
		{
			name: "missing tenant provider",
			cfg: &config.Config{
				Tenants: map[string]config.TenantConfig{"main": {}, "backup": {}},
				Dirs:    []config.DirConfig{{Tenant: "backup", Name: "docs", LocalPath: dir}},
			},
			provs: map[string]provider.StorageProvider{"main": prov},
		},
		{
			name: "nil tenant provider",
			cfg: &config.Config{
				Tenants: map[string]config.TenantConfig{"main": {}},
				Dirs:    []config.DirConfig{{Tenant: "main", Name: "docs", LocalPath: dir}},
			},
			provs: map[string]provider.StorageProvider{"main": nil},
		},
	}

	for _, tc := range cases {
		if _, err := New(tc.cfg, tc.provs, st, Options{}); err == nil {
			t.Fatalf("%s: expected fail-fast error, got nil", tc.name)
		}
	}
}

func TestSyncer_MultiTenantIsolationAndSelectors(t *testing.T) {
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "a", "shared")
	dirB := filepath.Join(tmp, "b", "shared")
	dirOnlyA := filepath.Join(tmp, "a", "only-a")
	for _, d := range []string{dirA, dirB, dirOnlyA} {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("from-a"), 0o600)
	_ = os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("from-b"), 0o600)
	_ = os.WriteFile(filepath.Join(dirOnlyA, "u.txt"), []byte("unique-a"), 0o600)

	provA := newMockSyncProvider()
	provB := newMockSyncProvider()
	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{Hostname: "skye"},
		Tenants: map[string]config.TenantConfig{
			"alpha": {},
			"beta":  {},
		},
		Dirs: []config.DirConfig{
			{Tenant: "alpha", Name: "shared", LocalPath: dirA, RemotePath: "/shared"},
			{Tenant: "beta", Name: "shared", LocalPath: dirB, RemotePath: "/shared"},
			{Tenant: "alpha", Name: "only-a", LocalPath: dirOnlyA, RemotePath: "/only-a"},
		},
	}

	var cbMu sync.Mutex
	var callbacks []string
	provs := map[string]provider.StorageProvider{"alpha": provA, "beta": provB}
	s, err := New(cfg, provs, st, Options{
		OnUploaded: func(tenant, remotePath string) {
			cbMu.Lock()
			callbacks = append(callbacks, tenant+":"+remotePath)
			cbMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	sum, err := s.Push(ctx, "", "", false)
	if err != nil {
		t.Fatalf("Push all: %v", err)
	}
	if sum.Uploaded != 3 {
		t.Fatalf("expected 3 uploaded across tenants, got %+v", sum)
	}
	if !provA.hasPath("/shared/a.txt") || !provA.hasPath("/only-a/u.txt") || provA.hasPath("/shared/b.txt") {
		t.Fatalf("tenant alpha isolation violated, calls=%v", provA.getPutCalls())
	}
	if !provB.hasPath("/shared/b.txt") || provB.hasPath("/shared/a.txt") {
		t.Fatalf("tenant beta isolation violated, calls=%v", provB.getPutCalls())
	}
	sort.Strings(callbacks)
	wantCB := []string{"alpha:/only-a/u.txt", "alpha:/shared/a.txt", "beta:/shared/b.txt"}
	if strings.Join(callbacks, ",") != strings.Join(wantCB, ",") {
		t.Fatalf("unexpected OnUploaded callbacks: got %v want %v", callbacks, wantCB)
	}

	// 跨租户同名目录使用裸名选择器必须显式报歧义错误。
	if _, err := s.Push(ctx, "", "shared", true); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for bare 'shared', got %v", err)
	}
	if _, err := s.Check(ctx, "", "shared"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error on Check bare 'shared', got %v", err)
	}

	// 使用 <tenant>/<dir> 或 --tenant 可明确消歧并路由至对应租户后端。
	itemsB, err := s.Check(ctx, "", "beta/shared")
	if err != nil || len(itemsB) != 1 || itemsB[0].Tenant != "beta" || itemsB[0].Status != StatusSynced {
		t.Fatalf("unexpected Check beta/shared: %+v err=%v", itemsB, err)
	}
	listsA, err := s.ListPair(ctx, "alpha", "shared")
	if err != nil || len(listsA) != 1 || listsA[0].Tenant != "alpha" || len(listsA[0].RemoteFiles) != 1 {
		t.Fatalf("unexpected ListPair alpha shared: %+v err=%v", listsA, err)
	}

	// 无重名的裸目录名在未传 tenantFilter 时可直接定位；未知租户显式报错。
	itemsOnlyA, err := s.Check(ctx, "", "only-a")
	if err != nil || len(itemsOnlyA) != 1 || itemsOnlyA[0].Tenant != "alpha" {
		t.Fatalf("unexpected Check only-a: %+v err=%v", itemsOnlyA, err)
	}
	if _, err := s.Push(ctx, "ghost", "", true); err == nil || !strings.Contains(err.Error(), "unknown tenant") {
		t.Fatalf("expected unknown tenant error, got %v", err)
	}
}
