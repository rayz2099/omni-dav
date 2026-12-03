package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
	"omni-dav/internal/store"
)

var testNow = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

func boolPtr(v bool) *bool { return &v }

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestTokenStore(t *testing.T, tok *store.Token) *store.TokenStore {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tokens.json")
	ts, err := store.NewTokenStore(
		p,
		store.WithLogger(discardLogger()),
		store.WithClock(func() time.Time { return testNow }),
	)
	if err != nil {
		t.Fatalf("NewTokenStore: %v", err)
	}
	if tok != nil {
		if err := ts.Save(tok); err != nil {
			t.Fatalf("TokenStore.Save: %v", err)
		}
	}
	return ts
}

const testTenant = "main"

var testTenantKey = TokenKey(testTenant)

func newTestProvider(t *testing.T, cfg config.BaiduConfig, ts *store.TokenStore, opts ...Option) *Provider {
	t.Helper()
	allOpts := append([]Option{
		WithClock(func() time.Time { return testNow }),
		WithLogger(discardLogger()),
	}, opts...)
	p, err := NewProvider(testTenant, cfg, ts, allOpts...)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

func validTestToken() *store.Token {
	return &store.Token{
		Provider:     testTenantKey,
		AccessToken:  "valid-at",
		RefreshToken: "valid-rt",
		ExpiresAt:    testNow.Add(24 * time.Hour),
	}
}

func testBaiduConfig(online bool, onlineURL string) config.BaiduConfig {
	return config.BaiduConfig{
		RemoteRoot:   "/apps/omni-dav/dav",
		UseOnlineAPI: boolPtr(online),
		OnlineAPIURL: onlineURL,
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		PartSizeMB:   0,
		UploadThread: 3,
		TPSLimit:     1000,
		DownloadUA:   "pan.baidu.com",
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func TestAutoRefreshOnlineAPIAndErrors(t *testing.T) {
	var renewCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/renewapi":
			renewCalls.Add(1)
			if r.URL.Query().Get("refresh_ui") == "bad-rt" {
				writeJSON(w, http.StatusOK, map[string]any{"text": "invalid refresh_ui token"})
				return
			}
			if r.URL.Query().Get("server_use") != "true" || r.URL.Query().Get("driver_txt") != "baiduyun_go" {
				t.Errorf("unexpected renewapi query: %s", r.URL.RawQuery)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"access_token":  "fresh-online-at",
				"refresh_token": "fresh-online-rt",
				"expires_in":    2592000,
			})
		case "/rest/2.0/xpan/file":
			if r.URL.Query().Get("access_token") != "fresh-online-at" {
				t.Errorf("expected refreshed token, got %q", r.URL.Query().Get("access_token"))
			}
			writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "list": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 距离过期仅剩 10 分钟（小于 1 小时窗口），首次调用自动触发续期并原子持久化。
	ts := newTestTokenStore(t, &store.Token{
		Provider:     testTenantKey,
		AccessToken:  "expiring-at",
		RefreshToken: "old-rt",
		ExpiresAt:    testNow.Add(10 * time.Minute),
	})
	p := newTestProvider(t, testBaiduConfig(true, srv.URL+"/renewapi"), ts, WithAPIBase(srv.URL))

	entries, err := p.List(context.Background(), "/")
	if err != nil || len(entries) != 0 {
		t.Fatalf("List: entries=%d err=%v", len(entries), err)
	}
	if renewCalls.Load() != 1 {
		t.Fatalf("expected 1 renew call, got %d", renewCalls.Load())
	}

	reloaded, err := store.NewTokenStore(ts.Path())
	if err != nil {
		t.Fatalf("reload TokenStore: %v", err)
	}
	gotTok, err := reloaded.Get(testTenantKey)
	if err != nil || gotTok.AccessToken != "fresh-online-at" || gotTok.RefreshToken != "fresh-online-rt" {
		t.Fatalf("unexpected persisted token: %+v err=%v", gotTok, err)
	}

	// 验证在线接口返回 text 错误时显式报错。
	if _, _, err := p.AuthWithRefreshToken(context.Background(), "bad-rt"); err == nil || !strings.Contains(err.Error(), "invalid refresh_ui token") {
		t.Fatalf("expected explicit online renewapi text error, got %v", err)
	}
}

func TestForcedRefreshOnTokenErrorsAndSingleflight(t *testing.T) {
	for _, errCode := range []int{111, -6, 20016, 20017} {
		t.Run(fmt.Sprintf("errno_%d", errCode), func(t *testing.T) {
			var oauthCalls atomic.Int32
			var listCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/2.0/token":
					n := oauthCalls.Add(1)
					q := r.URL.Query()
					if q.Get("grant_type") != "refresh_token" || q.Get("client_id") != "test-client-id" || q.Get("client_secret") != "test-client-secret" {
						t.Errorf("unexpected oauth refresh query: %s", r.URL.RawQuery)
					}
					writeJSON(w, http.StatusOK, map[string]any{
						"access_token":  fmt.Sprintf("at-v%d", n),
						"refresh_token": fmt.Sprintf("rt-v%d", n),
						"expires_in":    2592000,
					})
				case "/rest/2.0/xpan/file":
					listCalls.Add(1)
					if r.URL.Query().Get("access_token") == "stale-at" {
						writeJSON(w, http.StatusOK, map[string]any{
							"errno": errCode, "errmsg": "access token invalid", "request_id": 987654321,
						})
						return
					}
					writeJSON(w, http.StatusOK, map[string]any{
						"errno": 0,
						"list": []map[string]any{{
							"fs_id": 1001, "path": "/apps/omni-dav/dav/ok.txt",
							"server_filename": "ok.txt", "size": 12, "isdir": 0,
							"server_mtime": testNow.Unix(), "md5": "abc",
						}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			ts := newTestTokenStore(t, &store.Token{
				Provider:     testTenantKey,
				AccessToken:  "stale-at",
				RefreshToken: "rt-v0",
				ExpiresAt:    testNow.Add(24 * time.Hour),
			})
			p := newTestProvider(t, testBaiduConfig(false, ""), ts, WithAPIBase(srv.URL), WithOAuthBase(srv.URL))

			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					items, err := p.List(context.Background(), "/")
					if err != nil {
						errs <- err
						return
					}
					if len(items) != 1 || items[0].Path != "/ok.txt" {
						errs <- fmt.Errorf("unexpected items: %+v", items)
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("concurrent List failed: %v", err)
			}
			if oauthCalls.Load() != 1 {
				t.Fatalf("expected 1 singleflight refresh call, got %d", oauthCalls.Load())
			}
			if listCalls.Load() < 9 {
				t.Fatalf("expected retried list calls, got %d", listCalls.Load())
			}
		})
	}
}

func TestDeviceCodeAuthAndRefreshTokenVerify(t *testing.T) {
	var pollCount atomic.Int32
	var uinfoFail atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/2.0/device/code":
			if r.URL.Query().Get("scope") != "basic,netdisk" {
				t.Errorf("unexpected device scope: %s", r.URL.Query().Get("scope"))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"device_code": "dev-code-123", "user_code": "ABCD-1234",
				"verification_url": "https://openapi.baidu.com/device", "expires_in": 60, "interval": 1,
			})
		case "/oauth/2.0/token":
			grant := r.URL.Query().Get("grant_type")
			if grant == "device_token" {
				switch pollCount.Add(1) {
				case 1:
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "authorization_pending"})
				case 2:
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "slow_down"})
				default:
					writeJSON(w, http.StatusOK, map[string]any{
						"access_token": "dev-at", "refresh_token": "dev-rt", "expires_in": 2592000,
					})
				}
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"access_token": "manual-at", "refresh_token": "manual-rt", "expires_in": 2592000,
			})
		case "/rest/2.0/xpan/nas":
			if uinfoFail.Load() {
				writeJSON(w, http.StatusOK, map[string]any{"errno": -6, "errmsg": "uinfo invalid"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"errno": 0, "vip_type": 2, "uk": 4242, "netdisk_name": "linran",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ts := newTestTokenStore(t, nil)
	p := newTestProvider(t, testBaiduConfig(false, ""), ts,
		WithAPIBase(srv.URL), WithOAuthBase(srv.URL), withDevicePollInterval(5*time.Millisecond))

	dc, err := p.StartDeviceAuth(context.Background())
	if err != nil || dc.UserCode != "ABCD-1234" {
		t.Fatalf("StartDeviceAuth: dc=%+v err=%v", dc, err)
	}
	tok, uinfo, err := p.PollDeviceAuth(context.Background(), dc)
	if err != nil || tok.AccessToken != "dev-at" || uinfo.VIPType != 2 || uinfo.UK != 4242 {
		t.Fatalf("PollDeviceAuth: tok=%+v uinfo=%+v err=%v", tok, uinfo, err)
	}

	uinfoFail.Store(true)
	if _, _, err := p.AuthWithRefreshToken(context.Background(), "bad-verify-rt"); err == nil {
		t.Fatal("expected AuthWithRefreshToken error when uinfo fails")
	}
	if stored, err := ts.Get(testTenantKey); err != nil || stored.AccessToken != "dev-at" {
		t.Fatalf("expected TokenStore to keep dev-at on failed uinfo, got %+v err=%v", stored, err)
	}
}

func TestRateLimitBackoffAndImmediateNonZeroErrno(t *testing.T) {
	for _, code := range []int{31034, 31066} {
		t.Run(fmt.Sprintf("retry_succeed_%d", code), func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) <= 2 {
					writeJSON(w, http.StatusOK, map[string]any{"errno": code, "errmsg": "hit frequency control"})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "list": []any{}})
			}))
			defer srv.Close()

			p := newTestProvider(t, testBaiduConfig(true, srv.URL), newTestTokenStore(t, validTestToken()),
				WithAPIBase(srv.URL), WithRetryConfig(3, 5*time.Millisecond, 20*time.Millisecond))

			if _, err := p.List(context.Background(), "/"); err != nil {
				t.Fatalf("expected List to succeed after backoff retries, got %v", err)
			}
			if attempts.Load() != 3 {
				t.Fatalf("expected 3 attempts, got %d", attempts.Load())
			}
		})
	}

	t.Run("exhausted_retries_and_immediate_error", func(t *testing.T) {
		var attempts atomic.Int32
		var errCode atomic.Int32
		errCode.Store(31034)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"errno": errCode.Load(), "errmsg": "api error"})
		}))
		defer srv.Close()

		p := newTestProvider(t, testBaiduConfig(true, srv.URL), newTestTokenStore(t, validTestToken()),
			WithAPIBase(srv.URL), WithRetryConfig(2, 5*time.Millisecond, 10*time.Millisecond))

		_, err := p.List(context.Background(), "/")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Errno != 31034 || attempts.Load() != 3 {
			t.Fatalf("expected APIError 31034 in 3 attempts, got err=%v attempts=%d", err, attempts.Load())
		}

		attempts.Store(0)
		errCode.Store(-7)
		_, err = p.List(context.Background(), "/")
		if !errors.As(err, &apiErr) || apiErr.Errno != -7 || attempts.Load() != 1 {
			t.Fatalf("expected immediate APIError -7 in 1 attempt, got err=%v attempts=%d", err, attempts.Load())
		}
	})
}

func TestListPaginationStatAndRangeDownload(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1024 bytes
	var listPages atomic.Int32
	var dlAuthFail atomic.Bool
	var seenRedirectUA, seenRedirectRange string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/renewapi":
			writeJSON(w, http.StatusOK, map[string]any{
				"access_token": "refreshed-dl-at", "refresh_token": "refreshed-dl-rt", "expires_in": 2592000,
			})
		case "/rest/2.0/xpan/file":
			dir := r.URL.Query().Get("dir")
			if dir == "/apps/omni-dav/dav/missing" {
				writeJSON(w, http.StatusOK, map[string]any{"errno": -9, "errmsg": "dir not found"})
				return
			}
			if dir == "/apps/omni-dav/dav/photos" {
				writeJSON(w, http.StatusOK, map[string]any{
					"errno": 0,
					"list": []map[string]any{{
						"fs_id": 778899, "path": "/apps/omni-dav/dav/photos/sample.bin",
						"server_filename": "sample.bin", "size": len(payload), "isdir": 0,
						"server_mtime": testNow.Unix(), "md5": md5Hex(payload),
					}},
				})
				return
			}
			listPages.Add(1)
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			end := min(start+limit, 1205)
			items := make([]map[string]any, 0, end-start)
			for i := start; i < end; i++ {
				items = append(items, map[string]any{
					"fs_id": uint64(10000 + i), "path": fmt.Sprintf("/apps/omni-dav/dav/big/file-%04d.dat", i),
					"server_filename": fmt.Sprintf("file-%04d.dat", i), "size": 100, "isdir": 0,
				})
			}
			writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "list": items})
		case "/rest/2.0/xpan/multimedia":
			if r.URL.Query().Get("fsids") != "[778899]" || r.URL.Query().Get("dlink") != "1" {
				t.Errorf("unexpected filemetas query: %s", r.URL.RawQuery)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"errno": 0,
				"list":  []map[string]any{{"fs_id": 778899, "dlink": "http://" + r.Host + "/dl/778899"}},
			})
		case "/dl/778899":
			if dlAuthFail.Swap(false) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"errno": 111, "errmsg": "token expired"})
				return
			}
			if r.Header.Get("User-Agent") != "pan.baidu.com" {
				t.Errorf("dlink missing User-Agent: %q", r.Header.Get("User-Agent"))
			}
			http.Redirect(w, r, "/cdn/778899", http.StatusFound)
		case "/cdn/778899":
			seenRedirectUA = r.Header.Get("User-Agent")
			seenRedirectRange = r.Header.Get("Range")
			if seenRedirectRange == "" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
				return
			}
			parts := strings.SplitN(strings.TrimPrefix(seenRedirectRange, "bytes="), "-", 2)
			s, _ := strconv.Atoi(parts[0])
			e := len(payload) - 1
			if parts[1] != "" {
				e, _ = strconv.Atoi(parts[1])
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[s : e+1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := newTestProvider(t, testBaiduConfig(true, srv.URL+"/renewapi"), newTestTokenStore(t, validTestToken()), WithAPIBase(srv.URL))

	entries, err := p.List(context.Background(), "/big")
	if err != nil || len(entries) != 1205 || listPages.Load() != 2 {
		t.Fatalf("List /big: len=%d pages=%d err=%v", len(entries), listPages.Load(), err)
	}
	if entries[0].Path != "/big/file-0000.dat" || entries[1204].Path != "/big/file-1204.dat" {
		t.Fatalf("unexpected paths: first=%q last=%q", entries[0].Path, entries[1204].Path)
	}

	rootEntry, err := p.Stat(context.Background(), "/")
	if err != nil || !rootEntry.IsDir || rootEntry.Path != "/" {
		t.Fatalf("unexpected Stat(/): %+v err=%v", rootEntry, err)
	}
	fileEntry, err := p.Stat(context.Background(), "/photos/sample.bin")
	if err != nil || fileEntry.Size != int64(len(payload)) {
		t.Fatalf("unexpected Stat(sample.bin): %+v err=%v", fileEntry, err)
	}
	if _, err := p.Stat(context.Background(), "/photos/nope.bin"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := p.List(context.Background(), "/missing"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing dir, got %v", err)
	}

	// 验证 Range 下载、302 跳转透传 UA/Range 以及 dlink 遇 111 自动刷新重试。
	dlAuthFail.Store(true)
	rc, openEntry, err := p.Open(context.Background(), "/photos/sample.bin", 100, 64)
	if err != nil {
		t.Fatalf("Open range: %v", err)
	}
	gotSlice, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || openEntry.Path != "/photos/sample.bin" || !bytes.Equal(gotSlice, payload[100:164]) {
		t.Fatalf("range payload mismatch: err=%v len=%d", err, len(gotSlice))
	}
	if seenRedirectRange != "bytes=100-163" || seenRedirectUA != "pan.baidu.com" {
		t.Fatalf("redirect headers mismatch: ua=%q range=%q", seenRedirectUA, seenRedirectRange)
	}

	rc2, _, err := p.Open(context.Background(), "/photos/sample.bin", 900, -1)
	if err != nil {
		t.Fatalf("Open tail: %v", err)
	}
	gotTail, err := io.ReadAll(rc2)
	_ = rc2.Close()
	if err != nil || !bytes.Equal(gotTail, payload[900:]) {
		t.Fatalf("tail mismatch: err=%v len=%d", err, len(gotTail))
	}
}

func TestListMissingRootAndNotFoundLogLevel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/2.0/xpan/file" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"errno": -9, "errmsg": "file does not exist"})
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logOpts := &slog.HandlerOptions{Level: slog.LevelDebug}
	testLogger := slog.New(slog.NewTextHandler(&logBuf, logOpts))
	cfg := testBaiduConfig(true, srv.URL+"/renewapi")
	p := newTestProvider(t, cfg, newTestTokenStore(t, validTestToken()), WithAPIBase(srv.URL), WithLogger(testLogger))

	entries, err := p.List(context.Background(), "/")
	if err != nil {
		t.Fatalf("List(/) on missing remoteRoot should not error, got: %v", err)
	}
	if entries == nil || len(entries) != 0 {
		t.Fatalf("List(/) expected non-nil empty slice, got %#v", entries)
	}

	if _, err := p.List(context.Background(), "/missing"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("List(/missing) expected ErrNotFound, got %v", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "level=DEBUG") || !strings.Contains(logs, "errno=-9") {
		t.Fatalf("expected Debug log for errno -9, got:\n%s", logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Fatalf("errno -9 must not emit Error log, got:\n%s", logs)
	}
}

func TestVIPPartSizesAndEmptyFileRejection(t *testing.T) {
	for _, tc := range []struct {
		vipType  int
		wantSize int64
	}{
		{0, PartSizeNormal},
		{1, PartSizeVIP},
		{2, PartSizeSVIP},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "vip_type": tc.vipType})
		}))
		p := newTestProvider(t, testBaiduConfig(true, srv.URL), newTestTokenStore(t, validTestToken()), WithAPIBase(srv.URL))
		if err := p.Init(context.Background()); err != nil || p.partSize != tc.wantSize {
			t.Fatalf("vip=%d: partSize=%d want=%d err=%v", tc.vipType, p.partSize, tc.wantSize, err)
		}
		srv.Close()
	}

	cfg := testBaiduConfig(true, "https://unused.invalid")
	cfg.PartSizeMB = 8
	p := newTestProvider(t, cfg, newTestTokenStore(t, validTestToken()))
	if err := p.Init(context.Background()); err != nil || p.partSize != 8*1024*1024 {
		t.Fatalf("PartSizeMB=8 should override uinfo without network call: partSize=%d err=%v", p.partSize, err)
	}
	if _, err := p.Put(context.Background(), "/empty.txt", bytes.NewReader(nil), 0, testNow); !errors.Is(err, ErrBaiduEmptyFilesNotAllowed) {
		t.Fatalf("expected ErrBaiduEmptyFilesNotAllowed for size=0, got %v", err)
	}
	if _, err := p.Put(context.Background(), "/empty-pipe.txt", io.NopCloser(bytes.NewReader(nil)), -1, testNow); !errors.Is(err, ErrBaiduEmptyFilesNotAllowed) {
		t.Fatalf("expected ErrBaiduEmptyFilesNotAllowed for empty stream, got %v", err)
	}
}

func TestPutRapidUploadAndMultipartWithExpiredRetry(t *testing.T) {
	data := make([]byte, 600*1024)
	for i := range data {
		data[i] = byte((i*31 + i/257) % 251)
	}
	partSize := int64(200 * 1024)
	wantFullMD5 := md5Hex(data)
	wantSliceMD5 := md5Hex(data[:SliceMD5Size])
	wantBlocksJSON, _ := json.Marshal([]string{
		md5Hex(data[:200*1024]),
		md5Hex(data[200*1024 : 400*1024]),
		md5Hex(data[400*1024:]),
	})

	t.Run("rapid_upload_hit", func(t *testing.T) {
		var extraCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("method") != "precreate" {
				extraCalls.Add(1)
				http.NotFound(w, r)
				return
			}
			_ = r.ParseForm()
			if r.Form.Get("content-md5") != wantFullMD5 || r.Form.Get("slice-md5") != wantSliceMD5 || r.Form.Get("rtype") != "3" {
				t.Errorf("unexpected precreate params: %v", r.Form)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"errno": 0, "return_type": 2,
				"info": map[string]any{
					"fs_id": 555, "path": "/apps/omni-dav/dav/rapid.bin",
					"size": len(data), "mtime": testNow.Unix(), "md5": wantFullMD5,
				},
			})
		}))
		defer srv.Close()

		p := newTestProvider(t, testBaiduConfig(true, srv.URL), newTestTokenStore(t, validTestToken()),
			WithAPIBase(srv.URL), withPartSizeBytes(partSize))

		entry, err := p.Put(context.Background(), "/rapid.bin", bytes.NewReader(data), int64(len(data)), testNow)
		if err != nil || entry.Path != "/rapid.bin" || entry.ETag != wantFullMD5 || extraCalls.Load() != 0 {
			t.Fatalf("rapid upload mismatch: entry=%+v extraCalls=%d err=%v", entry, extraCalls.Load(), err)
		}
	})

	t.Run("seekable_stream_uploadid_expired_and_locate_fallback", func(t *testing.T) {
		var mu sync.Mutex
		var round atomic.Int32
		var locateFail atomic.Bool
		var locateOnUploadBase atomic.Int32
		var locateOnAPIBase atomic.Int32
		var nodeUploadHits atomic.Int32
		var fallbackUploadHits atomic.Int32
		uploadedParts := make(map[string][]byte)
		var createBlockList string

		handleChunk := func(counter *atomic.Int32) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				uid := r.URL.Query().Get("uploadid")
				partSeq := r.URL.Query().Get("partseq")

				mr, err := r.MultipartReader()
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				part, err := mr.NextPart()
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				partBytes, err := io.ReadAll(part)
				if err != nil {
					// uid-1 分片 1 失败时 errgroup 会取消兄弟协程在途连接，此处属预期客户端中止。
					if uid != "uid-1" {
						t.Errorf("ReadAll part (%s/%s): %v", uid, partSeq, err)
					}
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}

				if uid == "uid-1" && partSeq == "1" {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error_code": 31364, "error_msg": "uploadid invalid"})
					return
				}
				counter.Add(1)
				mu.Lock()
				uploadedParts[uid+":"+partSeq] = partBytes
				mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"md5": md5Hex(partBytes)})
			}
		}

		nodeSrv := httptest.NewServer(handleChunk(&nodeUploadHits))
		defer nodeSrv.Close()

		uploadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/rest/2.0/pcs/file" && r.URL.Query().Get("method") == "locateupload" {
				locateOnUploadBase.Add(1)
				if locateFail.Load() {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error_code": 500, "error_msg": "locate down"})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"error_code": 0, "servers": []map[string]string{{"server": nodeSrv.URL}},
				})
				return
			}
			if r.URL.Path == "/rest/2.0/pcs/superfile2" {
				handleChunk(&fallbackUploadHits)(w, r)
				return
			}
			http.NotFound(w, r)
		}))
		defer uploadSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/rest/2.0/pcs/file" || r.URL.Query().Get("method") == "locateupload" {
				locateOnAPIBase.Add(1)
				t.Errorf("locateupload must hit uploadBase, not apiBase (%s)", r.URL.String())
				http.NotFound(w, r)
				return
			}
			switch r.URL.Query().Get("method") {
			case "precreate":
				n := round.Add(1)
				writeJSON(w, http.StatusOK, map[string]any{
					"errno": 0, "return_type": 1, "uploadid": fmt.Sprintf("uid-%d", n), "block_list": []int{0, 1, 2},
				})
			case "create":
				_ = r.ParseForm()
				createBlockList = r.Form.Get("block_list")
				writeJSON(w, http.StatusOK, map[string]any{
					"errno": 0, "fs_id": 8888, "path": r.Form.Get("path"),
					"size": len(data), "mtime": testNow.Unix(), "md5": wantFullMD5,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		cfg := testBaiduConfig(true, apiSrv.URL)
		cfg.UploadAPI = uploadSrv.URL
		p := newTestProvider(t, cfg, newTestTokenStore(t, validTestToken()), WithAPIBase(apiSrv.URL), withPartSizeBytes(partSize))

		srcFile, err := os.CreateTemp(t.TempDir(), "src-*.bin")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		_, _ = srcFile.Write(data)
		_, _ = srcFile.Seek(0, io.SeekStart)
		defer srcFile.Close()

		entry, err := p.Put(context.Background(), "/backup/seekable.bin", srcFile, int64(len(data)), testNow)
		if err != nil || entry.Path != "/backup/seekable.bin" || round.Load() != 2 {
			t.Fatalf("Put seekable: entry=%+v round=%d err=%v", entry, round.Load(), err)
		}
		if locateOnUploadBase.Load() != 2 || locateOnAPIBase.Load() != 0 || nodeUploadHits.Load() < 3 {
			t.Fatalf("unexpected locate routing: uploadBase=%d apiBase=%d nodeHits=%d",
				locateOnUploadBase.Load(), locateOnAPIBase.Load(), nodeUploadHits.Load())
		}
		if createBlockList != string(wantBlocksJSON) {
			t.Fatalf("block_list mismatch: got %s want %s", createBlockList, string(wantBlocksJSON))
		}
		mu.Lock()
		gotUID2 := bytes.Join([][]byte{uploadedParts["uid-2:0"], uploadedParts["uid-2:1"], uploadedParts["uid-2:2"]}, nil)
		mu.Unlock()
		if !bytes.Equal(gotUID2, data) {
			t.Fatal("uid-2 uploaded payload mismatch")
		}

		// 验证纯管道流（未知大小）+ locateupload 失败回退至配置的 UploadAPI + 临时分片文件清理。
		spoolDir := t.TempDir()
		t.Setenv("TMPDIR", spoolDir)
		locateFail.Store(true)
		pr, pw := io.Pipe()
		go func() {
			_, wErr := pw.Write(data)
			_ = pw.CloseWithError(wErr)
		}()
		streamEntry, err := p.Put(context.Background(), "/backup/pipe.bin.gpg", pr, -1, testNow)
		if err != nil || streamEntry.Path != "/backup/pipe.bin.gpg" || streamEntry.Size != int64(len(data)) {
			t.Fatalf("Put stream: entry=%+v err=%v", streamEntry, err)
		}
		if locateOnUploadBase.Load() != 3 || locateOnAPIBase.Load() != 0 || fallbackUploadHits.Load() != 3 {
			t.Fatalf("unexpected locate fallback routing: uploadBase=%d apiBase=%d fallbackHits=%d",
				locateOnUploadBase.Load(), locateOnAPIBase.Load(), fallbackUploadHits.Load())
		}
		leftovers, err := os.ReadDir(spoolDir)
		if err != nil || len(leftovers) != 0 {
			t.Fatalf("expected spool temp file cleanup, leftovers=%d err=%v", len(leftovers), err)
		}
		mu.Lock()
		gotUID3 := bytes.Join([][]byte{uploadedParts["uid-3:0"], uploadedParts["uid-3:1"], uploadedParts["uid-3:2"]}, nil)
		mu.Unlock()
		if !bytes.Equal(gotUID3, data) {
			t.Fatal("uid-3 stream payload mismatch")
		}
	})

	for _, tc := range []struct {
		err  APIError
		want bool
	}{
		{APIError{Errno: 31364}, true},
		{APIError{Errno: 31299}, true},
		{APIError{Errno: -1, ErrMsg: "UploadID expired"}, true},
		{APIError{Errno: -1, ErrMsg: "uploadid not found"}, true},
		{APIError{Errno: -1, ErrMsg: "uploadid invalid"}, true},
		{APIError{Errno: -7, ErrMsg: "invalid filename"}, false},
	} {
		if got := tc.err.IsUploadIDExpired(); got != tc.want {
			t.Fatalf("IsUploadIDExpired(%+v)=%v want %v", tc.err, got, tc.want)
		}
	}
}

func TestMkdirRemoveMoveCopy(t *testing.T) {
	var createdDirs []string
	var fmCalls []struct {
		opera    string
		filelist string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "create":
			_ = r.ParseForm()
			p := r.Form.Get("path")
			if p == "/apps/omni-dav/dav/existing" || p == "/apps/omni-dav/dav/conflict-file" {
				writeJSON(w, http.StatusOK, map[string]any{"errno": -8, "errmsg": "exists"})
				return
			}
			createdDirs = append(createdDirs, p)
			writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "path": p, "isdir": 1})
		case "list":
			writeJSON(w, http.StatusOK, map[string]any{
				"errno": 0,
				"list": []map[string]any{
					{"fs_id": 1, "path": "/apps/omni-dav/dav/existing", "server_filename": "existing", "isdir": 1},
					{"fs_id": 2, "path": "/apps/omni-dav/dav/conflict-file", "server_filename": "conflict-file", "isdir": 0, "size": 10},
				},
			})
		case "filemanager":
			_ = r.ParseForm()
			opera := r.URL.Query().Get("opera")
			fl := r.Form.Get("filelist")
			fmCalls = append(fmCalls, struct{ opera, filelist string }{opera: opera, filelist: fl})
			if strings.Contains(fl, "fail-item") {
				writeJSON(w, http.StatusOK, map[string]any{
					"errno": 0,
					"info":  []map[string]any{{"errno": -9, "path": "/apps/omni-dav/dav/fail-item"}},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"errno": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logOpts := &slog.HandlerOptions{Level: slog.LevelDebug}
	testLogger := slog.New(slog.NewTextHandler(&logBuf, logOpts))
	p := newTestProvider(t, testBaiduConfig(true, srv.URL), newTestTokenStore(t, validTestToken()), WithAPIBase(srv.URL), WithLogger(testLogger))

	if err := p.Mkdir(context.Background(), "/existing/sub/leaf"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	wantDirs := []string{"/apps/omni-dav/dav/existing/sub", "/apps/omni-dav/dav/existing/sub/leaf"}
	if len(createdDirs) != len(wantDirs) || createdDirs[0] != wantDirs[0] || createdDirs[1] != wantDirs[1] {
		t.Fatalf("unexpected createdDirs: %v", createdDirs)
	}
	if err := p.Mkdir(context.Background(), "/conflict-file"); !errors.Is(err, provider.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists for file conflict, got %v", err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "level=DEBUG") || !strings.Contains(logs, "errno=-8") {
		t.Fatalf("expected Debug log for errno -8, got:\n%s", logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Fatalf("errno -8 must not emit Error log, got:\n%s", logs)
	}

	if err := p.Remove(context.Background(), "/a/old.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := p.Move(context.Background(), "/a/one.txt", "/a/two.txt"); err != nil {
		t.Fatalf("Move rename: %v", err)
	}
	if err := p.Move(context.Background(), "/a/two.txt", "/b/three.txt"); err != nil {
		t.Fatalf("Move cross-dir: %v", err)
	}
	if err := p.Copy(context.Background(), "/b/three.txt", "/c/four.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if len(fmCalls) != 4 || fmCalls[0].opera != "delete" || fmCalls[1].opera != "rename" || fmCalls[2].opera != "move" || fmCalls[3].opera != "copy" {
		t.Fatalf("unexpected filemanager calls: %+v", fmCalls)
	}
	if err := p.Remove(context.Background(), "/fail-item"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for item-level errno=-9, got %v", err)
	}
}

func TestMultiTenantTokenIsolationAndValidation(t *testing.T) {
	ts := newTestTokenStore(t, nil)
	cfg := testBaiduConfig(false, "")
	for _, bad := range []string{"", "a/b", "baidu:main", "a..b", "-bad"} {
		if _, err := NewProvider(bad, cfg, ts); err == nil {
			t.Fatalf("NewProvider(%q) succeeded, want error", bad)
		}
	}

	// 仅存在旧单租户键 "baidu" 时，多租户 Provider 严禁静默回退读取，必须返回 ErrTokenNotFound。
	legacyTok := &store.Token{Provider: ProviderName, AccessToken: "legacy-at", RefreshToken: "legacy-rt", ExpiresAt: testNow.Add(24 * time.Hour)}
	if err := ts.Save(legacyTok); err != nil {
		t.Fatalf("Save legacy token: %v", err)
	}

	var seenTokens []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenTokens = append(seenTokens, r.URL.Query().Get("access_token"))
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"errno": 0, "list": []any{}})
	}))
	defer srv.Close()

	clockOpt := WithClock(func() time.Time { return testNow })
	pMain, err := NewProvider("main", cfg, ts, WithAPIBase(srv.URL), clockOpt, WithLogger(discardLogger()))
	if err != nil {
		t.Fatalf("NewProvider(main): %v", err)
	}
	if pMain.Name() != "baidu:main" || pMain.Tenant() != "main" {
		t.Fatalf("unexpected identity: name=%q tenant=%q", pMain.Name(), pMain.Tenant())
	}
	if _, err := pMain.List(context.Background(), "/"); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("expected ErrTokenNotFound without legacy fallback, got %v", err)
	}

	// 分别写入 baidu:main 与 baidu:work 凭证，验证两个租户完全隔离。
	for _, tc := range []struct{ key, at string }{
		{TokenKey("main"), "at-main-secret"},
		{TokenKey("work"), "at-work-secret"},
	} {
		tok := &store.Token{Provider: tc.key, AccessToken: tc.at, RefreshToken: "rt-" + tc.key, ExpiresAt: testNow.Add(24 * time.Hour)}
		if err := ts.Save(tok); err != nil {
			t.Fatalf("Save %s: %v", tc.key, err)
		}
	}

	pWork, err := NewProvider("work", cfg, ts, WithAPIBase(srv.URL), clockOpt, WithLogger(discardLogger()))
	if err != nil {
		t.Fatalf("NewProvider(work): %v", err)
	}
	if _, err := pMain.List(context.Background(), "/"); err != nil {
		t.Fatalf("pMain.List: %v", err)
	}
	if _, err := pWork.List(context.Background(), "/"); err != nil {
		t.Fatalf("pWork.List: %v", err)
	}
	if len(seenTokens) != 2 || seenTokens[0] != "at-main-secret" || seenTokens[1] != "at-work-secret" {
		t.Fatalf("tenant token isolation failed: seen=%v", seenTokens)
	}
}

func TestAccessTokenRedactedInURLErrors(t *testing.T) {
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	const (
		secretAT = "super-secret-access-token-12345"
		secretRT = "super-secret-refresh-token-67890"
		secretCS = "super-secret-client-secret-abcde"
	)
	ts := newTestTokenStore(t, &store.Token{
		Provider: testTenantKey, AccessToken: secretAT, RefreshToken: secretRT, ExpiresAt: testNow.Add(24 * time.Hour),
	})
	cfg := testBaiduConfig(false, "")
	cfg.ClientSecret = secretCS

	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := newTestProvider(t, cfg, ts, WithAPIBase(closedURL), WithOAuthBase(closedURL), WithLogger(testLogger))

	// 1. OpenAPI 网络失败必须脱敏 access_token，且日志携带 tenant 字段。
	_, err := p.List(context.Background(), "/")
	if err == nil || strings.Contains(err.Error(), secretAT) || !strings.Contains(err.Error(), "access_token=REDACTED") {
		t.Fatalf("List error redaction failed: %v", err)
	}
	if logs := logBuf.String(); strings.Contains(logs, secretAT) || !strings.Contains(logs, "tenant=main") {
		t.Fatalf("logs redaction/tenant check failed:\n%s", logs)
	}

	// 2. OAuth 刷新网络失败必须脱敏 refresh_token 与 client_secret。
	_, _, authErr := p.AuthWithRefreshToken(context.Background(), secretRT)
	if authErr == nil || strings.Contains(authErr.Error(), secretRT) || strings.Contains(authErr.Error(), secretCS) {
		t.Fatalf("OAuth error leaked credentials: %v", authErr)
	}
	if !strings.Contains(authErr.Error(), "refresh_token=REDACTED") || !strings.Contains(authErr.Error(), "client_secret=REDACTED") {
		t.Fatalf("OAuth error missing redacted placeholders: %v", authErr)
	}
}
