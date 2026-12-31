package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
	"omni-dav/internal/server"
	"omni-dav/internal/syncer"
)

func TestResolveStatusURL(t *testing.T) {
	cases := []struct {
		name    string
		listen  string
		want    string
		wantErr bool
	}{
		{name: "port only", listen: ":18080", want: "http://127.0.0.1:18080/status"},
		{name: "ipv4 wildcard", listen: "0.0.0.0:18080", want: "http://127.0.0.1:18080/status"},
		{name: "ipv6 wildcard", listen: "[::]:18080", want: "http://127.0.0.1:18080/status"},
		{name: "explicit ip", listen: "192.0.2.10:18080", want: "http://192.0.2.10:18080/status"},
		{name: "ipv6 loopback", listen: "[::1]:18080", want: "http://[::1]:18080/status"},
		{name: "empty", listen: "", wantErr: true},
		{name: "missing port", listen: "127.0.0.1", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStatusURL(tc.listen)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.listen, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.listen, err)
			}
			if got != tc.want {
				t.Fatalf("resolveStatusURL(%q)=%q want %q", tc.listen, got, tc.want)
			}
		})
	}
}

func writeTestStatusConfig(t *testing.T, listen, user, pass string) string {
	t.Helper()
	tmp := t.TempDir()
	cfgFile := filepath.Join(tmp, "config.json")
	payload := map[string]any{
		"server": map[string]any{
			"listen":    listen,
			"davPrefix": "/dav",
			"hostname":  "lewis",
			"username":  user,
			"password":  pass,
		},
		"tokenStorePath": filepath.Join(tmp, "tokens.json"),
		"statePath":      filepath.Join(tmp, "state.json"),
		"tenants": map[string]any{
			"main": map[string]any{
				"baidu": map[string]any{
					"remoteRoot":   "/dav",
					"useOnlineAPI": false,
				},
			},
		},
		"dirs": []any{},
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(cfgFile, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgFile
}

func sampleStatusReport() syncer.StatusReport {
	now := time.Now().UTC().Truncate(time.Second)
	return syncer.StatusReport{
		Hostname:      "lewis",
		Tenants:       []string{"backup", "main"},
		StartedAt:     now.Add(-95 * time.Second),
		UptimeSeconds: 95,
		QueueLength:   1,
		Dirs: []syncer.DirProgress{
			{
				Tenant:               "main",
				Name:                 "notes",
				LocalPath:            "/data/notes",
				RemotePath:           "/dav/lewis/notes",
				Watch:                true,
				Interval:             "5m",
				State:                "syncing",
				TotalFiles:           10,
				TotalBytes:           10 * 1024 * 1024,
				SyncedFiles:          5,
				SyncedBytes:          5 * 1024 * 1024,
				PendingFiles:         5,
				PendingBytes:         5 * 1024 * 1024,
				PercentFiles:         50,
				PercentBytes:         50,
				SessionUploadedFiles: 2,
				SessionUploadedBytes: 2 * 1024 * 1024,
				FailedFiles:          0,
				SpeedBytesPerSec:     2 * 1024 * 1024,
				ETASeconds:           3,
				CurrentFile:          "big.tar.gz",
				CurrentFileSize:      5 * 1024 * 1024,
				CurrentFileStartedAt: now,
				LastSyncedFile:       "readme.md",
				LastSyncedAt:         now.Add(-2 * time.Second),
			},
			{
				Tenant:               "main",
				Name:                 "photos",
				LocalPath:            "/data/photos",
				RemotePath:           "/dav/lewis/photos",
				Watch:                false,
				Interval:             "10m",
				State:                "error",
				TotalFiles:           4,
				TotalBytes:           4096,
				SyncedFiles:          3,
				SyncedBytes:          3072,
				PendingFiles:         1,
				PendingBytes:         1024,
				PercentFiles:         75,
				PercentBytes:         75,
				SessionUploadedFiles: 0,
				SessionUploadedBytes: 0,
				FailedFiles:          1,
				LastError:            "upload timeout",
			},
			{
				Tenant:      "backup",
				Name:        "notes",
				LocalPath:   "/data/backup-notes",
				RemotePath:  "/backup/lewis/notes",
				Watch:       true,
				Interval:    "15m",
				State:       "idle",
				TotalFiles:  2,
				TotalBytes:  2048,
				SyncedFiles: 2,
				SyncedBytes: 2048,
			},
		},
	}
}

func TestStatusCmd_JSONAndTextWithBasicAuth(t *testing.T) {
	rep := sampleStatusReport()
	dummyCfg := &config.Config{
		Server: config.ServerConfig{
			Listen:    ":0",
			DavPrefix: "/dav",
			Hostname:  "lewis",
			Username:  "linran",
			Password:  "s3cr3t",
		},
	}
	davDummy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	opt := server.WithStatusProvider(func() any { return rep })
	srv, err := server.New(dummyCfg, davDummy, nullLog, opt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	listenAddr := ts.Listener.Addr().String()
	cfgFile := writeTestStatusConfig(t, listenAddr, "linran", "s3cr3t")

	// 1. 验证 --json 输出完整解码与字段一致性。
	var jsonBuf bytes.Buffer
	root := newRootCmd(nullLog)
	root.SetOut(&jsonBuf)
	root.SetErr(&jsonBuf)
	root.SetArgs([]string{"--config", cfgFile, "status", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("status --json failed: %v\noutput=%s", err, jsonBuf.String())
	}
	var got syncer.StatusReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal status json: %v\nraw=%s", err, jsonBuf.String())
	}
	if got.Hostname != "lewis" || got.QueueLength != 1 || len(got.Dirs) != 3 || len(got.Tenants) != 2 {
		t.Fatalf("unexpected decoded status report: %+v", got)
	}

	// 2. 验证 <tenant>/<dir> 选择器过滤与人类可读文本展示。
	var textBuf bytes.Buffer
	root2 := newRootCmd(nullLog)
	root2.SetOut(&textBuf)
	root2.SetErr(&textBuf)
	root2.SetArgs([]string{"--config", cfgFile, "status", "main/notes"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("status main/notes failed: %v\noutput=%s", err, textBuf.String())
	}
	out := textBuf.String()
	for _, want := range []string{"Hostname: lewis", "Tenants: main", "Queue: 1", "[main/notes] state=syncing", "5/10 (50.00%)", "2.00 MiB/s", "eta=3s", "Current: big.tar.gz"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in text output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[main/photos]") || strings.Contains(out, "[backup/notes]") {
		t.Fatalf("did not expect filtered out dirs in output:\n%s", out)
	}

	// 2b. 无歧义裸目录名 photos 应直接命中 main/photos。
	var bareBuf bytes.Buffer
	rootBare := newRootCmd(nullLog)
	rootBare.SetOut(&bareBuf)
	rootBare.SetErr(&bareBuf)
	rootBare.SetArgs([]string{"--config", cfgFile, "status", "photos"})
	if err := rootBare.Execute(); err != nil {
		t.Fatalf("status photos failed: %v", err)
	}
	if !strings.Contains(bareBuf.String(), "[main/photos] state=error") {
		t.Fatalf("expected [main/photos] in output:\n%s", bareBuf.String())
	}

	// 2c. 跨租户重名的裸目录 notes 必须显式报歧义错误。
	rootAmb := newRootCmd(nullLog)
	rootAmb.SetOut(io.Discard)
	rootAmb.SetErr(io.Discard)
	rootAmb.SetArgs([]string{"--config", cfgFile, "status", "notes"})
	if err := rootAmb.Execute(); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for bare notes, got %v", err)
	}

	// 2d. --tenant 过滤应仅返回目标租户目录，且 --tenant 与 <tenant>/<dir> 冲突时显式报错。
	var tenantBuf bytes.Buffer
	rootTenant := newRootCmd(nullLog)
	rootTenant.SetOut(&tenantBuf)
	rootTenant.SetErr(&tenantBuf)
	rootTenant.SetArgs([]string{"--config", cfgFile, "status", "--tenant", "backup"})
	if err := rootTenant.Execute(); err != nil {
		t.Fatalf("status --tenant backup failed: %v", err)
	}
	if !strings.Contains(tenantBuf.String(), "[backup/notes]") || strings.Contains(tenantBuf.String(), "[main/") {
		t.Fatalf("unexpected --tenant backup output:\n%s", tenantBuf.String())
	}

	rootConflict := newRootCmd(nullLog)
	rootConflict.SetOut(io.Discard)
	rootConflict.SetErr(io.Discard)
	rootConflict.SetArgs([]string{"--config", cfgFile, "status", "--tenant", "backup", "main/notes"})
	if err := rootConflict.Execute(); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	// 3. 指定不存在的目录或租户应显式报错。
	root3 := newRootCmd(nullLog)
	root3.SetOut(io.Discard)
	root3.SetErr(io.Discard)
	root3.SetArgs([]string{"--config", cfgFile, "status", "missing-dir"})
	if err := root3.Execute(); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error for missing-dir, got %v", err)
	}

	root3b := newRootCmd(nullLog)
	root3b.SetOut(io.Discard)
	root3b.SetErr(io.Discard)
	root3b.SetArgs([]string{"--config", cfgFile, "status", "--tenant", "ghost"})
	if err := root3b.Execute(); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error for ghost tenant, got %v", err)
	}

	// 4. 凭据错误时应显式返回 HTTP 401 错误。
	badCredCfg := writeTestStatusConfig(t, listenAddr, "linran", "wrong-pass")
	root4 := newRootCmd(nullLog)
	root4.SetOut(io.Discard)
	root4.SetErr(io.Discard)
	root4.SetArgs([]string{"--config", badCredCfg, "status"})
	if err := root4.Execute(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error on wrong basic auth, got %v", err)
	}
}

func TestStatusCmd_ErrorsAndWatchLoop(t *testing.T) {
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. 服务端返回 503（未配置 status provider）必须显式失败。
	dummyCfg := &config.Config{Server: config.ServerConfig{Listen: ":0", DavPrefix: "/dav", Hostname: "lewis"}}
	davDummy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv503, err := server.New(dummyCfg, davDummy, nullLog)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts503 := httptest.NewServer(srv503.Handler())
	defer ts503.Close()

	cfg503 := writeTestStatusConfig(t, ts503.Listener.Addr().String(), "", "")
	root := newRootCmd(nullLog)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--config", cfg503, "status"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected 503 error, got %v", err)
	}

	// 2. 不可达端口必须显式报错（关闭测试服务后的地址）。
	closedTS := httptest.NewServer(http.NotFoundHandler())
	closedAddr := closedTS.Listener.Addr().String()
	closedTS.Close()
	cfgClosed := writeTestStatusConfig(t, closedAddr, "", "")
	rootClosed := newRootCmd(nullLog)
	rootClosed.SetOut(io.Discard)
	rootClosed.SetErr(io.Discard)
	rootClosed.SetArgs([]string{"--config", cfgClosed, "status"})
	if err := rootClosed.Execute(); err == nil {
		t.Fatal("expected error for unreachable server")
	}

	// 3. 验证 watch 轮询循环可周期拉取并在 ctx 取消后干净退出。
	var hits atomic.Int32
	tsWatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		rep := sampleStatusReport()
		rep.QueueLength = int(n)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rep)
	}))
	defer tsWatch.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var watchOut bytes.Buffer
	opt := statusRunOptions{
		endpoint: tsWatch.URL,
		watch:    true,
		interval: 20 * time.Millisecond,
		out:      &watchOut,
	}
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if hits.Load() >= 3 {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if err := executeStatusLoop(ctx, tsWatch.Client(), opt); err != nil {
		t.Fatalf("executeStatusLoop failed: %v", err)
	}
	if hits.Load() < 3 {
		t.Fatalf("expected at least 3 watch polls, got %d", hits.Load())
	}
	if !strings.Contains(watchOut.String(), "--- ") {
		t.Fatalf("expected periodic separator in watch output:\n%s", watchOut.String())
	}
}

func TestStatusCmd_ProviderBreakersJSONAndTable(t *testing.T) {
	nullLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	nextRetry := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	rep := statusResponse{
		StatusReport: sampleStatusReport(),
		Providers: map[string]provider.BreakerStatus{
			"intranet": {
				State:               provider.BreakerOpen,
				ConsecutiveFailures: 4,
				RetryAfterSeconds:   20,
				LastError:           "dial tcp 10.0.0.5:9000: i/o timeout",
				NextRetryAt:         &nextRetry,
			},
			"main": {
				State:               provider.BreakerClosed,
				ConsecutiveFailures: 0,
				RetryAfterSeconds:   0,
			},
			"staging": {
				State:               provider.BreakerHalfOpen,
				ConsecutiveFailures: 2,
				RetryAfterSeconds:   5,
				LastError:           "tls handshake timeout",
			},
		},
	}

	dummyCfg := &config.Config{
		Server: config.ServerConfig{
			Listen:    ":0",
			DavPrefix: "/dav",
			Hostname:  "lewis",
		},
	}
	davDummy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv, err := server.New(dummyCfg, davDummy, nullLog, server.WithStatusProvider(func() any { return rep }))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	cfgFile := writeTestStatusConfig(t, ts.Listener.Addr().String(), "", "")

	// 1. --json 保持向后兼容原有字段并完整输出 providers 熔断状态。
	var jsonBuf bytes.Buffer
	rootJSON := newRootCmd(nullLog)
	rootJSON.SetOut(&jsonBuf)
	rootJSON.SetErr(&jsonBuf)
	rootJSON.SetArgs([]string{"--config", cfgFile, "status", "--json"})
	if err := rootJSON.Execute(); err != nil {
		t.Fatalf("status --json failed: %v\noutput=%s", err, jsonBuf.String())
	}
	var got statusResponse
	if err := json.Unmarshal(jsonBuf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal statusResponse: %v\nraw=%s", err, jsonBuf.String())
	}
	if got.Hostname != "lewis" || len(got.Dirs) != 3 || len(got.Providers) != 3 {
		t.Fatalf("unexpected decoded statusResponse: %+v", got)
	}
	if got.Providers["intranet"].State != provider.BreakerOpen || got.Providers["intranet"].RetryAfterSeconds != 20 {
		t.Fatalf("unexpected intranet breaker: %+v", got.Providers["intranet"])
	}

	// 2. 文本输出应渲染 Providers 表格（含租户名、状态、失败次数、retryAfter、lastError）。
	var textBuf bytes.Buffer
	rootText := newRootCmd(nullLog)
	rootText.SetOut(&textBuf)
	rootText.SetErr(&textBuf)
	rootText.SetArgs([]string{"--config", cfgFile, "status"})
	if err := rootText.Execute(); err != nil {
		t.Fatalf("status text failed: %v\noutput=%s", err, textBuf.String())
	}
	out := textBuf.String()
	for _, want := range []string{
		"Providers:",
		"TENANT",
		"STATE",
		"RETRY_AFTER",
		"LAST_ERROR",
		"intranet",
		"open",
		"20s",
		"dial tcp 10.0.0.5:9000: i/o timeout",
		"main",
		"closed",
		"staging",
		"half-open",
		"5s",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in status text output:\n%s", want, out)
		}
	}

	// 3. 按 --tenant 过滤仅保留目标租户的熔断状态（即使该租户无同步目录也能查询）。
	var filterBuf bytes.Buffer
	rootFilter := newRootCmd(nullLog)
	rootFilter.SetOut(&filterBuf)
	rootFilter.SetErr(&filterBuf)
	rootFilter.SetArgs([]string{"--config", cfgFile, "status", "--tenant", "intranet"})
	if err := rootFilter.Execute(); err != nil {
		t.Fatalf("status --tenant intranet failed: %v\noutput=%s", err, filterBuf.String())
	}
	fOut := filterBuf.String()
	if !strings.Contains(fOut, "intranet") || !strings.Contains(fOut, "open") {
		t.Fatalf("expected intranet breaker in filtered output:\n%s", fOut)
	}
	if strings.Contains(fOut, "staging") {
		t.Fatalf("did not expect other providers in --tenant intranet output:\n%s", fOut)
	}
}
