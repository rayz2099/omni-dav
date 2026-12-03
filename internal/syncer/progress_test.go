package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/cryptox"
	"omni-dav/internal/provider"
)

func TestSyncerStatus_BaselineFromPrepopulatedState(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "notes")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f1 := filepath.Join(dir, "old.txt")
	if err := os.WriteFile(f1, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write old: %v", err)
	}

	prov := newMockSyncProvider()
	stPath := filepath.Join(tmp, "state.json")
	st1, err := NewStateStore(stPath)
	if err != nil {
		t.Fatalf("NewStateStore 1: %v", err)
	}
	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "notes", LocalPath: dir, RemotePath: "/notes", Watch: boolPtr(false), Interval: "1m"},
		},
	}
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	provs1 := map[string]provider.StorageProvider{"main": prov}
	s1, err := New(cfg, provs1, st1, Options{Logger: nullLog})
	if err != nil {
		t.Fatalf("New s1: %v", err)
	}
	if _, err := s1.Push(context.Background(), "", "", false); err != nil {
		t.Fatalf("initial Push: %v", err)
	}

	// 模拟进程重启前新增第二个未同步文件，并阻塞其上传以验证重启后的存量基线恢复。
	f2 := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(f2, []byte("world!!"), 0o600); err != nil {
		t.Fatalf("write new: %v", err)
	}

	st2, err := NewStateStore(stPath)
	if err != nil {
		t.Fatalf("NewStateStore 2: %v", err)
	}
	newStarted := make(chan struct{})
	var startOnce sync.Once
	newRelease := make(chan struct{})
	gatedProv := &hookedSyncProvider{
		mockSyncProvider: prov,
		onPut: func(ctx context.Context, p string) error {
			if p == "/notes/new.txt" {
				startOnce.Do(func() { close(newStarted) })
				select {
				case <-newRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}
	provs2 := map[string]provider.StorageProvider{"main": gatedProv}
	s2, err := New(cfg, provs2, st2, Options{Logger: nullLog})
	if err != nil {
		t.Fatalf("New s2: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- s2.Run(ctx)
	}()

	select {
	case <-newStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for new.txt upload start")
	}

	mid := s2.Status()
	if mid.Hostname != "lewis" {
		t.Fatalf("expected hostname lewis, got %q", mid.Hostname)
	}
	if len(mid.Dirs) != 1 {
		t.Fatalf("expected 1 dir progress, got %d", len(mid.Dirs))
	}
	dp := mid.Dirs[0]
	if dp.State != stateSyncing {
		t.Fatalf("expected state syncing while upload blocked, got %q", dp.State)
	}
	if dp.TotalFiles != 2 || dp.TotalBytes != 12 {
		t.Fatalf("expected total 2 files / 12 bytes, got %d / %d", dp.TotalFiles, dp.TotalBytes)
	}
	if dp.SyncedFiles != 1 || dp.SyncedBytes != 5 {
		t.Fatalf("expected baseline synced 1 file / 5 bytes, got %d / %d", dp.SyncedFiles, dp.SyncedBytes)
	}
	if dp.PendingFiles != 1 || dp.PendingBytes != 7 {
		t.Fatalf("expected pending 1 file / 7 bytes, got %d / %d", dp.PendingFiles, dp.PendingBytes)
	}
	if dp.CurrentFile != "new.txt" || dp.CurrentFileSize != 7 {
		t.Fatalf("unexpected current file: %q (%d)", dp.CurrentFile, dp.CurrentFileSize)
	}
	if dp.CurrentFileStartedAt.IsZero() {
		t.Fatal("expected non-zero CurrentFileStartedAt")
	}

	close(newRelease)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		after := s2.Status()
		d := after.Dirs[0]
		if d.State == stateIdle && d.SyncedFiles == 2 {
			if d.SyncedBytes != 12 || d.PendingFiles != 0 || d.PendingBytes != 0 {
				t.Fatalf("unexpected settled counters: %+v", d)
			}
			if d.PercentFiles != 100 || d.PercentBytes != 100 {
				t.Fatalf("expected 100%% completion, got files=%.2f bytes=%.2f", d.PercentFiles, d.PercentBytes)
			}
			if d.SessionUploadedFiles != 1 || d.SessionUploadedBytes != 7 {
				t.Fatalf("expected only new file counted in session uploads, got %d / %d", d.SessionUploadedFiles, d.SessionUploadedBytes)
			}
			if d.CurrentFile != "" || d.LastSyncedFile != "new.txt" {
				t.Fatalf("unexpected current/last synced: cur=%q last=%q", d.CurrentFile, d.LastSyncedFile)
			}
			cancel()
			if runErr := <-errCh; runErr != nil {
				t.Fatalf("Run exit error: %v", runErr)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for idle settled state, last=%+v", s2.Status())
}

func TestSyncerStatus_InflightSpeedETAQueueAndConcurrentReads(t *testing.T) {
	tmp := t.TempDir()
	d1 := filepath.Join(tmp, "alpha")
	d2 := filepath.Join(tmp, "beta")
	if err := os.MkdirAll(d1, 0o755); err != nil {
		t.Fatalf("mkdir alpha: %v", err)
	}
	if err := os.MkdirAll(d2, 0o755); err != nil {
		t.Fatalf("mkdir beta: %v", err)
	}

	buf1 := make([]byte, 1024)
	buf2 := make([]byte, 4096)
	_ = os.WriteFile(filepath.Join(d1, "a1.bin"), buf1, 0o600)
	_ = os.WriteFile(filepath.Join(d1, "a2.bin"), buf2, 0o600)
	_ = os.WriteFile(filepath.Join(d2, "b1.bin"), buf1, 0o600)

	a2Started := make(chan struct{})
	var a2Once sync.Once
	a2Release := make(chan struct{})

	prov := &hookedSyncProvider{
		mockSyncProvider: newMockSyncProvider(),
		onPut: func(ctx context.Context, p string) error {
			if p == "/alpha/a1.bin" {
				time.Sleep(25 * time.Millisecond)
				return nil
			}
			if p == "/alpha/a2.bin" {
				a2Once.Do(func() { close(a2Started) })
				select {
				case <-a2Release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	stPath := filepath.Join(tmp, "state.json")
	st, err := NewStateStore(stPath)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "alpha", LocalPath: d1, RemotePath: "/alpha", Watch: boolPtr(false), Interval: "1m"},
			{Tenant: "main", Name: "beta", LocalPath: d2, RemotePath: "/beta", Watch: boolPtr(false), Interval: "1m"},
		},
	}
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{Logger: nullLog})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Run(ctx)
	}()

	select {
	case <-a2Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a2.bin upload")
	}

	// 在上传阻塞期间并发多次读取 Status 与 QueueLength，验证在 -race 下无数据竞争且字段语义自洽。
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rep := s.Status()
				_ = s.QueueLength()
				for _, dp := range rep.Dirs {
					if dp.SyncedFiles > dp.TotalFiles || dp.SyncedBytes > dp.TotalBytes {
						t.Errorf("invariant violated: %+v", dp)
					}
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}

	mid := s.Status()
	alphaDP := mid.Dirs[0]
	if alphaDP.SpeedBytesPerSec <= 0 {
		t.Fatalf("expected positive speed after a1.bin, got %v", alphaDP.SpeedBytesPerSec)
	}
	if alphaDP.ETASeconds <= 0 {
		t.Fatalf("expected positive ETA while a2.bin pending, got %d", alphaDP.ETASeconds)
	}

	close(a2Release)
	wg.Wait()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		done := s.Status()
		if done.QueueLength == 0 && done.Dirs[0].State == stateIdle && done.Dirs[1].State == stateIdle {
			if done.Dirs[0].SyncedFiles != 2 || done.Dirs[1].SyncedFiles != 1 {
				t.Fatalf("unexpected final synced files: %+v", done.Dirs)
			}
			// 本地修改文件并再次推送，校验重复同步不会使 SyncedFiles > TotalFiles。
			modPath := filepath.Join(d1, "a1.bin")
			_ = os.WriteFile(modPath, make([]byte, 2048), 0o600)
			if _, err := s.Push(ctx, "", "alpha", false); err != nil {
				t.Fatalf("second Push: %v", err)
			}
			rep2 := s.Status()
			d0 := rep2.Dirs[0]
			if d0.TotalFiles != 2 || d0.SyncedFiles != 2 {
				t.Fatalf("expected invariant 2/2 after overwrite, got %d/%d", d0.SyncedFiles, d0.TotalFiles)
			}
			if d0.TotalBytes != 6144 || d0.SyncedBytes != 6144 {
				t.Fatalf("expected bytes 6144/6144 after overwrite, got %d/%d", d0.SyncedBytes, d0.TotalBytes)
			}
			cancel()
			if runErr := <-errCh; runErr != nil {
				t.Fatalf("Run exit: %v", runErr)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for idle, last=%+v", s.Status())
}

func TestSyncerStatus_FailureSetsErrorStateAndRecovers(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "docs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "bad.txt"), []byte("boom"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("good"), 0o600)

	var failBad atomic.Bool
	failBad.Store(true)
	prov := &hookedSyncProvider{
		mockSyncProvider: newMockSyncProvider(),
		onPut: func(_ context.Context, p string) error {
			if failBad.Load() && p == "/docs/bad.txt" {
				return errors.New("put boom")
			}
			return nil
		},
	}

	stPath := filepath.Join(tmp, "state.json")
	st, err := NewStateStore(stPath)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	cfg := &config.Config{
		Server:  config.ServerConfig{Hostname: "lewis"},
		Tenants: map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "docs", LocalPath: dir, RemotePath: "/docs"},
		},
	}
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{Logger: nullLog})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := s.Push(context.Background(), "", "", false); err == nil {
		t.Fatal("expected error from Push when bad.txt fails")
	}

	errRep := s.Status()
	dp := errRep.Dirs[0]
	if dp.State != stateError {
		t.Fatalf("expected state error, got %q", dp.State)
	}
	if dp.FailedFiles != 1 {
		t.Fatalf("expected FailedFiles=1, got %d", dp.FailedFiles)
	}
	if dp.LastError == "" {
		t.Fatal("expected non-empty LastError")
	}
	if dp.CurrentFile != "" {
		t.Fatalf("expected CurrentFile cleared after scan failure, got %q", dp.CurrentFile)
	}
	if dp.SyncedFiles != 1 || dp.PendingFiles != 1 {
		t.Fatalf("expected 1 synced + 1 pending, got %+v", dp)
	}

	// 错误恢复后再次推送应回到 idle，Pending 清零且 SyncedFiles 达到 TotalFiles。
	failBad.Store(false)
	if _, err := s.Push(context.Background(), "", "", false); err != nil {
		t.Fatalf("recovery Push: %v", err)
	}
	recRep := s.Status()
	recDP := recRep.Dirs[0]
	if recDP.State != stateIdle {
		t.Fatalf("expected idle after recovery, got %q", recDP.State)
	}
	if recDP.SyncedFiles != 2 || recDP.PendingFiles != 0 {
		t.Fatalf("expected 2 synced + 0 pending after recovery, got %+v", recDP)
	}
}

func TestSyncerStatus_MultiTenantSameDirNameNoCollision(t *testing.T) {
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "a", "docs")
	dirB := filepath.Join(tmp, "b", "docs")
	_ = os.MkdirAll(dirA, 0o755)
	_ = os.MkdirAll(dirB, 0o755)
	_ = os.WriteFile(filepath.Join(dirA, "a1.txt"), []byte("alpha-data"), 0o600)
	_ = os.WriteFile(filepath.Join(dirB, "b1.txt"), []byte("beta-1"), 0o600)
	_ = os.WriteFile(filepath.Join(dirB, "b2.txt"), []byte("beta-22"), 0o600)

	provA := newMockSyncProvider()
	provB := newMockSyncProvider()
	st, err := NewStateStore(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{Hostname: "skye"},
		Tenants: map[string]config.TenantConfig{
			"beta":  {},
			"alpha": {},
		},
		Dirs: []config.DirConfig{
			{Tenant: "alpha", Name: "docs", LocalPath: dirA, RemotePath: "/docs"},
			{Tenant: "beta", Name: "docs", LocalPath: dirB, RemotePath: "/docs"},
		},
	}
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	provs := map[string]provider.StorageProvider{"alpha": provA, "beta": provB}
	s, err := New(cfg, provs, st, Options{Logger: nullLog})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 仅推送 alpha/docs，验证同名目录 beta/docs 的进度完全隔离不被覆盖。
	if _, err := s.Push(context.Background(), "alpha", "docs", false); err != nil {
		t.Fatalf("Push alpha/docs: %v", err)
	}

	rep := s.Status()
	if len(rep.Tenants) != 2 || rep.Tenants[0] != "alpha" || rep.Tenants[1] != "beta" {
		t.Fatalf("expected sorted tenants [alpha beta], got %v", rep.Tenants)
	}
	if len(rep.Dirs) != 2 {
		t.Fatalf("expected 2 dir progress entries, got %d", len(rep.Dirs))
	}
	dpA, dpB := rep.Dirs[0], rep.Dirs[1]
	if dpA.Tenant != "alpha" || dpA.Name != "docs" || dpA.SyncedFiles != 1 || dpA.SessionUploadedFiles != 1 {
		t.Fatalf("unexpected alpha/docs progress: %+v", dpA)
	}
	if dpB.Tenant != "beta" || dpB.Name != "docs" || dpB.SyncedFiles != 0 || dpB.SessionUploadedFiles != 0 {
		t.Fatalf("unexpected beta/docs progress (collided with alpha?): %+v", dpB)
	}
}

func TestSyncer_V1StateJSONZeroReupload(t *testing.T) {
	tmp := t.TempDir()
	plainDir := filepath.Join(tmp, "nas-001")
	encDir := filepath.Join(tmp, "nomad-minio")
	_ = os.MkdirAll(plainDir, 0o755)
	_ = os.MkdirAll(encDir, 0o755)

	plainFile := filepath.Join(plainDir, "photo.jpg")
	encFile := filepath.Join(encDir, "data.bin")
	_ = os.WriteFile(plainFile, []byte("jpeg-bytes"), 0o600)
	_ = os.WriteFile(encFile, []byte("minio-bytes"), 0o600)

	plainInfo, _ := os.Stat(plainFile)
	encInfo, _ := os.Stat(encFile)
	keyB64 := cryptox.GenerateKey()

	cfg := &config.Config{
		Server:     config.ServerConfig{Hostname: "skye"},
		Encryption: config.EncryptionConfig{Key: keyB64},
		Tenants:    map[string]config.TenantConfig{"main": {}},
		Dirs: []config.DirConfig{
			{Tenant: "main", Name: "nas-001", LocalPath: plainDir},
			{Tenant: "main", Name: "nomad-minio", LocalPath: encDir, Plugins: []string{"enc"}},
		},
	}

	// 构造与现网 skye 完全一致的 v1 state.json（以 filepath.Clean(localPath) 为 key）。
	v1State := map[string]any{
		"version": 1,
		"files": map[string]any{
			filepath.Clean(plainFile): map[string]any{
				"localPath":     filepath.Clean(plainFile),
				"size":          plainInfo.Size(),
				"mtimeUnixNano": plainInfo.ModTime().UnixNano(),
				"remotePath":    cfg.ResolveDirRemotePath(cfg.Dirs[0]) + "/photo.jpg",
				"pluginsHash":   ComputePluginsHash(nil, keyB64),
				"updatedAt":     1700000000,
			},
			filepath.Clean(encFile): map[string]any{
				"localPath":     filepath.Clean(encFile),
				"size":          encInfo.Size(),
				"mtimeUnixNano": encInfo.ModTime().UnixNano(),
				"remotePath":    cfg.ResolveDirRemotePath(cfg.Dirs[1]) + "/data.bin.enc",
				"pluginsHash":   ComputePluginsHash([]string{"enc"}, keyB64),
				"updatedAt":     1700000000,
			},
		},
	}
	raw, err := json.Marshal(v1State)
	if err != nil {
		t.Fatalf("marshal v1 state: %v", err)
	}
	statePath := filepath.Join(tmp, "state.json")
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		t.Fatalf("write v1 state.json: %v", err)
	}

	st, err := NewStateStore(statePath)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	prov := newMockSyncProvider()
	provs := map[string]provider.StorageProvider{"main": prov}
	s, err := New(cfg, provs, st, Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sum, err := s.Push(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("Push with v1 state: %v", err)
	}
	if sum.Uploaded != 0 || sum.SkippedUnchanged != 2 {
		t.Fatalf("expected zero re-upload from v1 state.json, got %+v", sum)
	}
	if calls := prov.getPutCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 Put calls, got %v", calls)
	}
	rep := s.Status()
	if len(rep.Dirs) != 2 || rep.Dirs[0].SyncedFiles != 1 || rep.Dirs[1].SyncedFiles != 1 {
		t.Fatalf("expected 100%% synced status from v1 state.json, got %+v", rep.Dirs)
	}
}
