package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
	"omni-dav/internal/provider/baidu"
	"omni-dav/internal/store"
)

type mockAuthProvider struct {
	rtCalled    string
	startCalled bool
	pollCalled  bool
	deviceResp  *baidu.DeviceCodeResp
	tok         *store.Token
	uinfo       *baidu.UInfoResp
	startErr    error
	pollErr     error
	refreshErr  error
}

func (m *mockAuthProvider) AuthWithRefreshToken(_ context.Context, rt string) (*store.Token, *baidu.UInfoResp, error) {
	m.rtCalled = rt
	if m.refreshErr != nil {
		return nil, nil, m.refreshErr
	}
	return m.tok, m.uinfo, nil
}

func (m *mockAuthProvider) StartDeviceAuth(_ context.Context) (*baidu.DeviceCodeResp, error) {
	m.startCalled = true
	if m.startErr != nil {
		return nil, m.startErr
	}
	return m.deviceResp, nil
}

func (m *mockAuthProvider) PollDeviceAuth(_ context.Context, _ *baidu.DeviceCodeResp) (*store.Token, *baidu.UInfoResp, error) {
	m.pollCalled = true
	if m.pollErr != nil {
		return nil, nil, m.pollErr
	}
	return m.tok, m.uinfo, nil
}

func TestBuildDeviceVerifyURL(t *testing.T) {
	cases := []struct {
		name      string
		verifyURL string
		userCode  string
		want      string
	}{
		{
			name:      "plain url",
			verifyURL: "https://openapi.baidu.com/device",
			userCode:  "ABCD-1234",
			want:      "https://openapi.baidu.com/device?code=ABCD-1234",
		},
		{
			name:      "existing query param",
			verifyURL: "https://openapi.baidu.com/device?from=cli",
			userCode:  "wxyz9876",
			want:      "https://openapi.baidu.com/device?from=cli&code=wxyz9876",
		},
		{
			name:      "trailing question mark",
			verifyURL: "https://openapi.baidu.com/device?",
			userCode:  "code1",
			want:      "https://openapi.baidu.com/device?code=code1",
		},
		{
			name:      "trailing ampersand",
			verifyURL: "https://openapi.baidu.com/device?lang=zh&",
			userCode:  "code2",
			want:      "https://openapi.baidu.com/device?lang=zh&code=code2",
		},
		{
			name:      "overwrite existing code param",
			verifyURL: "https://openapi.baidu.com/device?code=old&lang=zh",
			userCode:  "new1",
			want:      "https://openapi.baidu.com/device?code=new1&lang=zh",
		},
		{
			name:      "empty user code returns base url",
			verifyURL: "https://openapi.baidu.com/device",
			userCode:  "   ",
			want:      "https://openapi.baidu.com/device",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildDeviceVerifyURL(tc.verifyURL, tc.userCode)
			if got != tc.want {
				t.Fatalf("buildDeviceVerifyURL(%q, %q) = %q, want %q", tc.verifyURL, tc.userCode, got, tc.want)
			}
		})
	}
}

func writeTestMultiTenantConfig(t *testing.T, tenants map[string]any, dirs []any) string {
	t.Helper()
	tmp := t.TempDir()
	cfgFile := filepath.Join(tmp, "config.json")
	payload := map[string]any{
		"server": map[string]any{
			"listen":    "127.0.0.1:18080",
			"davPrefix": "/dav",
			"hostname":  "test-host",
		},
		"tokenStorePath": filepath.Join(tmp, "tokens.json"),
		"statePath":      filepath.Join(tmp, "state.json"),
		"tenants":        tenants,
		"dirs":           dirs,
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

func TestAuthCmd_TenantValidationAndConfigChecks(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("missing tenant flag rejected", func(t *testing.T) {
		root := newRootCmd(logger)
		root.SilenceErrors = true
		root.SetArgs([]string{"auth"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "--tenant") {
			t.Fatalf("expected missing --tenant error, got %v", err)
		}
	})

	t.Run("invalid tenant name rejected", func(t *testing.T) {
		root := newRootCmd(logger)
		root.SilenceErrors = true
		root.SetArgs([]string{"auth", "--tenant", "bad/name"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "invalid --tenant") {
			t.Fatalf("expected invalid --tenant error, got %v", err)
		}
	})

	t.Run("conflict refresh-token and device", func(t *testing.T) {
		root := newRootCmd(logger)
		root.SilenceErrors = true
		root.SetArgs([]string{"auth", "--tenant", "main", "--refresh-token", "rt-abc", "--device"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "cannot specify both") {
			t.Fatalf("expected flag conflict error, got %v", err)
		}
	})

	t.Run("missing custom config must not bootstrap", func(t *testing.T) {
		customCfg := filepath.Join(t.TempDir(), "nested", "custom.json")
		root := newRootCmd(logger)
		root.SilenceErrors = true
		root.SetArgs([]string{"--config", customCfg, "auth", "--tenant", "main"})
		err := root.Execute()
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist for missing custom config, got %v", err)
		}
		if _, statErr := os.Stat(customCfg); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("custom config must not be created automatically, stat err=%v", statErr)
		}
	})

	t.Run("undefined tenant in existing config rejected", func(t *testing.T) {
		cfgFile := writeTestMultiTenantConfig(t, map[string]any{
			"main": map[string]any{
				"baidu": map[string]any{"remoteRoot": "/dav"},
			},
		}, []any{})
		root := newRootCmd(logger)
		root.SilenceErrors = true
		root.SetArgs([]string{"--config", cfgFile, "auth", "--tenant", "backup"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), `tenant "backup" is not defined`) {
			t.Fatalf("expected undefined tenant error, got %v", err)
		}
	})
}

func TestExecuteAuth_DeviceDefaultAndRefreshToken(t *testing.T) {
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("default device flow with qr code", func(t *testing.T) {
		var buf bytes.Buffer
		prov := &mockAuthProvider{
			deviceResp: &baidu.DeviceCodeResp{
				DeviceCode:      "dev-1",
				UserCode:        "U-8899",
				VerificationURL: "https://openapi.baidu.com/device",
				QRCodeURL:       "https://openapi.baidu.com/qrcode/1",
			},
			tok:   &store.Token{ExpiresAt: exp},
			uinfo: &baidu.UInfoResp{UK: 42, VIPType: 2},
		}
		err := executeAuth(context.Background(), &buf, "main", prov, "/var/lib/omni-dav/tokens.json", "")
		if err != nil {
			t.Fatalf("executeAuth device failed: %v", err)
		}
		if !prov.startCalled || !prov.pollCalled {
			t.Fatalf("expected StartDeviceAuth and PollDeviceAuth called, start=%v poll=%v", prov.startCalled, prov.pollCalled)
		}
		out := buf.String()
		for _, want := range []string{
			"Open this URL in your browser (e.g. on macOS) to authorize:",
			"  https://openapi.baidu.com/device?code=U-8899",
			"(Or visit https://openapi.baidu.com/device and enter code: U-8899)",
			"QR code URL: https://openapi.baidu.com/qrcode/1",
			"Waiting for authorization in browser...",
			"device auth ok: tenant=main uk=42 vip=2 expires=2026-12-01T00:00:00Z store=/var/lib/omni-dav/tokens.json",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("device flow omits empty qr code", func(t *testing.T) {
		var buf bytes.Buffer
		prov := &mockAuthProvider{
			deviceResp: &baidu.DeviceCodeResp{
				DeviceCode:      "dev-2",
				UserCode:        "X123",
				VerificationURL: "https://openapi.baidu.com/device?from=cli",
			},
			tok:   &store.Token{ExpiresAt: exp},
			uinfo: &baidu.UInfoResp{UK: 7, VIPType: 0},
		}
		if err := executeAuth(context.Background(), &buf, "backup", prov, "/var/lib/omni-dav/tokens.json", ""); err != nil {
			t.Fatalf("executeAuth device failed: %v", err)
		}
		out := buf.String()
		if strings.Contains(out, "QR code URL:") {
			t.Fatalf("unexpected QR code line when empty:\n%s", out)
		}
		if !strings.Contains(out, "  https://openapi.baidu.com/device?from=cli&code=X123") {
			t.Fatalf("expected &code appended:\n%s", out)
		}
		if !strings.Contains(out, "device auth ok: tenant=backup uk=7 vip=0") {
			t.Fatalf("expected tenant=backup in output:\n%s", out)
		}
	})

	t.Run("refresh token flow", func(t *testing.T) {
		var buf bytes.Buffer
		prov := &mockAuthProvider{
			tok:   &store.Token{ExpiresAt: exp},
			uinfo: &baidu.UInfoResp{UK: 99, VIPType: 1},
		}
		if err := executeAuth(context.Background(), &buf, "main", prov, "/var/lib/omni-dav/tokens.json", "  rt-secret  "); err != nil {
			t.Fatalf("executeAuth refresh token failed: %v", err)
		}
		if prov.rtCalled != "rt-secret" {
			t.Fatalf("expected trimmed refresh token, got %q", prov.rtCalled)
		}
		if prov.startCalled || prov.pollCalled {
			t.Fatalf("refresh token mode must not invoke device auth")
		}
		if !strings.Contains(buf.String(), "authenticated ok: tenant=main uk=99 vip=1") {
			t.Fatalf("unexpected refresh output:\n%s", buf.String())
		}
	})
}

func TestLsCmd_OfflineMultiTenant(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfgFile := writeTestMultiTenantConfig(t,
		map[string]any{
			"main":   map[string]any{"baidu": map[string]any{"remoteRoot": "/dav"}},
			"backup": map[string]any{"baidu": map[string]any{"remoteRoot": "/backup"}},
		},
		[]any{
			map[string]any{"tenant": "main", "name": "notes", "localPath": "/data/main-notes"},
			map[string]any{"tenant": "backup", "name": "notes", "localPath": "/data/backup-notes"},
		},
	)

	var allOut bytes.Buffer
	root := newRootCmd(logger)
	root.SetOut(&allOut)
	root.SetErr(&allOut)
	root.SetArgs([]string{"--config", cfgFile, "ls"})
	if err := root.Execute(); err != nil {
		t.Fatalf("ls failed: %v\nout=%s", err, allOut.String())
	}
	for _, want := range []string{"TENANT", "main", "backup", "/data/main-notes", "/data/backup-notes"} {
		if !strings.Contains(allOut.String(), want) {
			t.Fatalf("expected %q in ls output:\n%s", want, allOut.String())
		}
	}

	var filteredOut bytes.Buffer
	root2 := newRootCmd(logger)
	root2.SetOut(&filteredOut)
	root2.SetErr(&filteredOut)
	root2.SetArgs([]string{"--config", cfgFile, "ls", "--tenant", "main"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("ls --tenant main failed: %v", err)
	}
	if !strings.Contains(filteredOut.String(), "/data/main-notes") || strings.Contains(filteredOut.String(), "/data/backup-notes") {
		t.Fatalf("unexpected filtered ls output:\n%s", filteredOut.String())
	}

	root3 := newRootCmd(logger)
	root3.SetOut(io.Discard)
	root3.SetErr(io.Discard)
	root3.SetArgs([]string{"--config", cfgFile, "ls", "--tenant", "ghost"})
	if err := root3.Execute(); err == nil || !strings.Contains(err.Error(), "unknown tenant") {
		t.Fatalf("expected unknown tenant error, got %v", err)
	}
}

func TestBuildMultiTenantFS(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfgFile := writeTestMultiTenantConfig(t,
		map[string]any{
			"main":   map[string]any{"baidu": map[string]any{"remoteRoot": "/dav"}},
			"backup": map[string]any{"baidu": map[string]any{"remoteRoot": "/backup"}},
		},
		[]any{
			map[string]any{"tenant": "main", "name": "notes", "localPath": "/data/main-notes"},
			map[string]any{"tenant": "backup", "name": "notes", "localPath": "/data/backup-notes"},
		},
	)
	cfg, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	ts, err := store.NewTokenStore(cfg.TokenStorePath, store.WithLogger(logger))
	if err != nil {
		t.Fatalf("NewTokenStore: %v", err)
	}
	provs := make(map[string]provider.StorageProvider, len(cfg.Tenants))
	for _, tenant := range cfg.TenantNames() {
		p, pErr := baidu.NewProvider(tenant, *cfg.Tenants[tenant].Baidu, ts, baidu.WithLogger(logger))
		if pErr != nil {
			t.Fatalf("NewProvider(%s): %v", tenant, pErr)
		}
		provs[tenant] = p
	}
	mfs, err := buildMultiTenantFS(cfg, provs, logger)
	if err != nil {
		t.Fatalf("buildMultiTenantFS: %v", err)
	}
	names := mfs.TenantNames()
	if len(names) != 2 || names[0] != "backup" || names[1] != "main" {
		t.Fatalf("unexpected TenantNames: %v", names)
	}
}

func TestAuthCmd_RejectsS3Tenant(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfgFile := writeTestMultiTenantConfig(t, map[string]any{
		"minio": map[string]any{
			"s3": map[string]any{
				"endpoint":  "http://127.0.0.1:9000",
				"accessKey": "ak-test",
				"secretKey": "sk-test",
			},
		},
	}, []any{})

	root := newRootCmd(logger)
	root.SilenceErrors = true
	root.SetArgs([]string{"--config", cfgFile, "auth", "--tenant", "minio"})
	err := root.Execute()
	if err == nil {
		t.Fatal("expected auth to reject S3 tenant")
	}
	for _, want := range []string{"S3", "accessKey/secretKey", "OAuth"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q in error, got: %v", want, err)
		}
	}
}

func TestBuildProviders_MixedBaiduAndS3AndPerTenantReadOnlyAndBreakerStatus(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfgFile := writeTestMultiTenantConfig(t, map[string]any{
		"main": map[string]any{
			"baidu": map[string]any{"remoteRoot": "/dav"},
		},
		"minio": map[string]any{
			"readOnly": true,
			"s3": map[string]any{
				"endpoint":  "http://127.0.0.1:19000",
				"bucket":    "archive",
				"accessKey": "ak-test",
				"secretKey": "sk-test",
			},
		},
	}, []any{})

	deps, err := loadRuntimeDeps(context.Background(), cfgFile, logger, false)
	if err != nil {
		t.Fatalf("loadRuntimeDeps: %v", err)
	}
	if len(deps.providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(deps.providers))
	}
	if deps.providers["main"].Name() != "baidu:main" {
		t.Fatalf("expected main provider baidu:main, got %q", deps.providers["main"].Name())
	}
	if deps.providers["minio"].Name() != "s3" {
		t.Fatalf("expected minio provider s3, got %q", deps.providers["minio"].Name())
	}

	// 验证单租户 readOnly 精确透传到目标 *dav.FS，而不影响同网关内的可写租户。
	mfs, err := buildMultiTenantFS(deps.cfg, deps.providers, logger)
	if err != nil {
		t.Fatalf("buildMultiTenantFS: %v", err)
	}
	minioFS, ok := mfs.TenantFS("minio")
	if !ok || !minioFS.ReadOnly() {
		t.Fatalf("expected minio tenant FS to be readOnly=true (ok=%v)", ok)
	}
	mainFS, ok := mfs.TenantFS("main")
	if !ok || mainFS.ReadOnly() {
		t.Fatalf("expected main tenant FS to be readOnly=false (ok=%v)", ok)
	}

	// 验证 /status 熔断器采集仅收集实现 HealthReporter 的 S3 租户，且初始状态为 closed。
	breakers := collectProviderBreakers(deps.providers)
	if len(breakers) != 1 {
		t.Fatalf("expected 1 breaker reporter (minio), got %+v", breakers)
	}
	bs, ok := breakers["minio"]
	if !ok || bs.State != provider.BreakerClosed {
		t.Fatalf("expected minio breaker closed, got ok=%v status=%+v", ok, bs)
	}
}
