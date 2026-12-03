package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/store"
)

func TestTokenStoreSaveGetReloadAndPermissions(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "nested", "tokens.json")

	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	ts, err := store.NewTokenStore(tokenPath, store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewTokenStore() failed: %v", err)
	}

	if _, err := ts.Get("baidu"); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("Get(missing) error = %v, want ErrTokenNotFound", err)
	}

	want := &store.Token{
		Provider:     "baidu",
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
		ExpiresAt:    now.Add(24 * time.Hour),
	}
	if err := ts.Save(want); err != nil {
		t.Fatalf("Save() failed: %v", err)
	}

	// 验证落盘文件权限严格为 0600，且目录无残留临时文件。
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("Stat(%s) failed: %v", tokenPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", perm)
	}
	entries, err := os.ReadDir(filepath.Dir(tokenPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "tokens.json" {
		t.Fatalf("unexpected files in store dir: %v", entries)
	}

	// 确认 Get 返回拷贝，外部修改不影响内存存储。
	got, err := ts.Get("baidu")
	if err != nil {
		t.Fatalf("Get(baidu) failed: %v", err)
	}
	got.AccessToken = "mutated"

	gotAgain, err := ts.Get("baidu")
	if err != nil {
		t.Fatalf("Get(baidu) second time failed: %v", err)
	}
	if gotAgain.AccessToken != "at-1" {
		t.Fatalf("store was mutated externally: got %q, want at-1", gotAgain.AccessToken)
	}

	// 重新加载后应完整恢复凭证。
	reloaded, err := store.NewTokenStore(tokenPath)
	if err != nil {
		t.Fatalf("reload NewTokenStore() failed: %v", err)
	}
	afterReload, err := reloaded.Get("baidu")
	if err != nil {
		t.Fatalf("reloaded.Get() failed: %v", err)
	}
	if afterReload.AccessToken != "at-1" || afterReload.RefreshToken != "rt-1" {
		t.Fatalf("reloaded token mismatch: %+v", afterReload)
	}
	if !afterReload.UpdatedAt.Equal(now) {
		t.Fatalf("UpdatedAt = %v, want %v", afterReload.UpdatedAt, now)
	}
}

func TestTokenStoreCorruptFileReturnsError(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(tokenPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewTokenStore(tokenPath); err == nil {
		t.Fatal("NewTokenStore(corrupt) succeeded, want error")
	}
}

func TestTokenStoreRefreshWindowAndForce(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "tokens.json")
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	ts, err := store.NewTokenStore(
		tokenPath,
		store.WithClock(func() time.Time { return now }),
		store.WithRefreshWindow(time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 未保存凭证时必须返回 ErrTokenNotFound。
	if _, err := ts.Refresh(context.Background(), "baidu", false, func(context.Context, *store.Token) (*store.Token, error) {
		t.Fatal("callback should not be called when token is absent")
		return nil, nil
	}); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("Refresh(missing) error = %v, want ErrTokenNotFound", err)
	}

	// 距离过期还有 2 小时（> 1h 窗口），force=false 时不应触发刷新。
	if err := ts.Save(&store.Token{
		Provider:     "baidu",
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
		ExpiresAt:    now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	var calls int
	tok, err := ts.Refresh(context.Background(), "baidu", false, func(ctx context.Context, cur *store.Token) (*store.Token, error) {
		calls++
		return nil, nil
	})
	if err != nil {
		t.Fatalf("Refresh(fresh) failed: %v", err)
	}
	if calls != 0 || tok.AccessToken != "at-1" {
		t.Fatalf("fresh token unexpectedly refreshed: calls=%d tok=%+v", calls, tok)
	}

	// force=true 强制刷新，应轮换 refresh_token 并落盘。
	tok, err = ts.Refresh(context.Background(), "baidu", true, func(ctx context.Context, cur *store.Token) (*store.Token, error) {
		calls++
		if cur.RefreshToken != "rt-1" {
			return nil, fmt.Errorf("unexpected refresh token %q", cur.RefreshToken)
		}
		return &store.Token{
			Provider:     "baidu",
			AccessToken:  "at-2",
			RefreshToken: "rt-2",
			ExpiresAt:    now.Add(30 * time.Minute),
		}, nil
	})
	if err != nil {
		t.Fatalf("Refresh(force) failed: %v", err)
	}
	if calls != 1 || tok.RefreshToken != "rt-2" {
		t.Fatalf("force refresh mismatch: calls=%d tok=%+v", calls, tok)
	}

	// 此时距离过期仅剩 30 分钟（<= 1h 窗口），force=false 也应自动刷新并拿到 rt-2。
	tok, err = ts.Refresh(context.Background(), "baidu", false, func(ctx context.Context, cur *store.Token) (*store.Token, error) {
		calls++
		if cur.RefreshToken != "rt-2" {
			return nil, fmt.Errorf("expected latest rt-2, got %q", cur.RefreshToken)
		}
		return &store.Token{
			Provider:     "baidu",
			AccessToken:  "at-3",
			RefreshToken: "rt-3",
			ExpiresAt:    now.Add(24 * time.Hour),
		}, nil
	})
	if err != nil {
		t.Fatalf("Refresh(window) failed: %v", err)
	}
	if calls != 2 || tok.RefreshToken != "rt-3" {
		t.Fatalf("window refresh mismatch: calls=%d tok=%+v", calls, tok)
	}

	// 验证最新 Token 已持久化到磁盘。
	reloaded, err := store.NewTokenStore(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	diskTok, err := reloaded.Get("baidu")
	if err != nil {
		t.Fatal(err)
	}
	if diskTok.AccessToken != "at-3" || diskTok.RefreshToken != "rt-3" {
		t.Fatalf("disk token = %+v, want at-3/rt-3", diskTok)
	}
}

func TestTokenStoreConcurrentSingleflightRefresh(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "tokens.json")
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	ts, err := store.NewTokenStore(
		tokenPath,
		store.WithClock(func() time.Time { return now }),
		store.WithRefreshWindow(time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := ts.Save(&store.Token{
		Provider:     "baidu",
		AccessToken:  "old-at",
		RefreshToken: "old-rt",
		ExpiresAt:    now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	const workers = 20
	var calls atomic.Int32
	startGate := make(chan struct{})
	inFlight := make(chan struct{}, 1)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	results := make(chan *store.Token, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			tok, refreshErr := ts.Refresh(context.Background(), "baidu", false, func(ctx context.Context, cur *store.Token) (*store.Token, error) {
				n := calls.Add(1)
				if n == 1 {
					// 模拟网络刷新耗时，确保所有并发协程重叠进入 singleflight。
					select {
					case inFlight <- struct{}{}:
					default:
					}
					time.Sleep(40 * time.Millisecond)
				}
				return &store.Token{
					Provider:     "baidu",
					AccessToken:  "new-at",
					RefreshToken: "new-rt",
					ExpiresAt:    now.Add(24 * time.Hour),
				}, nil
			})
			if refreshErr != nil {
				errs <- refreshErr
				return
			}
			results <- tok
		}()
	}

	close(startGate)
	wg.Wait()
	close(errs)
	close(results)

	for e := range errs {
		t.Fatalf("concurrent Refresh error: %v", e)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh callback executed %d times across %d goroutines, want 1", got, workers)
	}

	count := 0
	for tok := range results {
		count++
		if tok.AccessToken != "new-at" || tok.RefreshToken != "new-rt" {
			t.Fatalf("worker received unexpected token: %+v", tok)
		}
	}
	if count != workers {
		t.Fatalf("received %d tokens, want %d", count, workers)
	}

	// 确认最终盘上无多余 .tmp 文件，且保存的是轮换后的新凭证。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "tokens.json" {
		t.Fatalf("unexpected files after atomic write: %v", entries)
	}
}

func TestTokenStorePersistFailureRollsBackMemory(t *testing.T) {
	dir := t.TempDir()
	// 故意将存储路径指向一个已存在的目录，使 os.Rename 必败，验证无静默吞错且内存不漂移。
	badPath := filepath.Join(dir, "as-directory")
	if err := os.MkdirAll(badPath, 0o700); err != nil {
		t.Fatal(err)
	}

	ts, err := store.NewTokenStore(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Save(&store.Token{
		Provider:     "baidu",
		AccessToken:  "at-orig",
		RefreshToken: "rt-orig",
		ExpiresAt:    time.Now().Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 另建一个路径指向目录的 store，测试 Save 失败。
	tsBad, err := store.NewTokenStore(filepath.Join(badPath, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tsBad.Path(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := tsBad.Save(&store.Token{
		Provider:     "baidu",
		AccessToken:  "at-x",
		RefreshToken: "rt-x",
	}); err == nil {
		t.Fatal("Save() over directory succeeded, want error")
	}
	if _, err := tsBad.Get("baidu"); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("memory state leaked after failed Save: %v", err)
	}
}
