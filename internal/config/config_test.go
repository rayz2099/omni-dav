package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"omni-dav/internal/config"
)

func TestDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got := config.DefaultPath()
	want := filepath.Join(home, ".config", "omni-dav", "config.json")
	if got != want {
		t.Fatalf("DefaultPath() = %q, want %q", got, want)
	}
}

func TestParseJSONCDefaultsAndExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	raw := `
	{
		// 单行注释与尾逗号，字符串内的 // 不应被误删
		"server": {
			"hostname": "lewis",
		},
		/* 块注释
		   多行说明 */
		"tenants": {
			"work": {
				"baidu": {
					"remoteRoot": "/work-dav/",
				},
			},
			"main": {
				"baidu": {
					"onlineAPIURL": "https://api.oplist.org/baiduyun/renewapi", // 行尾注释
				},
			},
		},
		"dirs": [
			{
				"tenant": "main",
				"localPath": "${HOME}/notes",
				"plugins": ["enc"],
			},
			{
				"tenant": "work",
				"name": "photos",
				"localPath": "$HOME/photos",
				"remotePath": "/custom/photos/",
				"skipHidden": false,
				"watch": false,
			},
		],
	}
	`

	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() unexpected error: %v", err)
	}

	if cfg.Server.Listen != "127.0.0.2:18080" {
		t.Errorf("Server.Listen = %q, want 127.0.0.2:18080", cfg.Server.Listen)
	}
	if cfg.Server.DavPrefix != "/dav" {
		t.Errorf("Server.DavPrefix = %q, want /dav", cfg.Server.DavPrefix)
	}
	if cfg.EffectiveHostname() != "lewis" {
		t.Errorf("EffectiveHostname() = %q, want lewis", cfg.EffectiveHostname())
	}

	wantTokens := filepath.Join(home, ".local", "share", "omni-dav", "tokens.json")
	if cfg.TokenStorePath != wantTokens {
		t.Errorf("TokenStorePath = %q, want %q", cfg.TokenStorePath, wantTokens)
	}
	wantState := filepath.Join(home, ".local", "share", "omni-dav", "state.json")
	if cfg.StatePath != wantState {
		t.Errorf("StatePath = %q, want %q", cfg.StatePath, wantState)
	}

	// 验证 TenantNames 按字典序返回且 DirsForTenant 准确分组。
	if got := cfg.TenantNames(); !reflect.DeepEqual(got, []string{"main", "work"}) {
		t.Fatalf("TenantNames() = %v, want [main work]", got)
	}
	mainDirs := cfg.DirsForTenant("main")
	if len(mainDirs) != 1 || mainDirs[0].EffectiveName() != "notes" {
		t.Fatalf("DirsForTenant(main) = %+v", mainDirs)
	}
	workDirs := cfg.DirsForTenant("work")
	if len(workDirs) != 1 || workDirs[0].EffectiveName() != "photos" {
		t.Fatalf("DirsForTenant(work) = %+v", workDirs)
	}

	mainBaidu := cfg.Tenants["main"].Baidu
	if mainBaidu.RemoteRoot != "/dav" {
		t.Errorf("main RemoteRoot = %q, want /dav", mainBaidu.RemoteRoot)
	}
	if mainBaidu.EffectiveUseOnlineAPI() {
		t.Errorf("main EffectiveUseOnlineAPI() = true, want false by default")
	}
	if mainBaidu.ClientID != config.DefaultBaiduClientID || mainBaidu.ClientSecret != config.DefaultBaiduClientSecret {
		t.Errorf("main default credentials mismatch: id=%q secret=%q", mainBaidu.ClientID, mainBaidu.ClientSecret)
	}
	if mainBaidu.UploadThread != 3 || mainBaidu.TPSLimit != 3 {
		t.Errorf("main thread/tps = %d/%d, want 3/3", mainBaidu.UploadThread, mainBaidu.TPSLimit)
	}
	if mainBaidu.DownloadUA != "pan.baidu.com" {
		t.Errorf("main DownloadUA = %q, want pan.baidu.com", mainBaidu.DownloadUA)
	}
	if cfg.Tenants["work"].Baidu.RemoteRoot != "/work-dav" {
		t.Errorf("work RemoteRoot = %q, want /work-dav", cfg.Tenants["work"].Baidu.RemoteRoot)
	}

	if cfg.Encryption.Key != "" {
		t.Errorf("Encryption.Key = %q, want empty by default", cfg.Encryption.Key)
	}

	// 验证目录默认映射与显式布尔覆盖。
	d0 := cfg.Dirs[0]
	wantLocal0 := filepath.Join(home, "notes")
	if d0.LocalPath != wantLocal0 {
		t.Errorf("Dirs[0].LocalPath = %q, want %q", d0.LocalPath, wantLocal0)
	}
	wantRemote0 := "/lewis" + filepath.ToSlash(wantLocal0)
	if got := cfg.ResolveDirRemotePath(d0); got != wantRemote0 {
		t.Errorf("ResolveDirRemotePath(d0) = %q, want %q", got, wantRemote0)
	}
	if d0.EffectiveName() != "notes" {
		t.Errorf("Dirs[0].EffectiveName() = %q, want notes", d0.EffectiveName())
	}
	if !d0.EffectiveSkipHidden() || !d0.EffectiveWatch() {
		t.Errorf("Dirs[0] skipHidden/watch = %v/%v, want true/true", d0.EffectiveSkipHidden(), d0.EffectiveWatch())
	}
	if !d0.HasPlugin("enc") || d0.HasPlugin("archive+enc") {
		t.Errorf("Dirs[0].HasPlugin mismatch: %+v", d0.Plugins)
	}
	if dur, err := d0.IntervalDuration(); err != nil || dur != 5*time.Minute {
		t.Errorf("Dirs[0].IntervalDuration() = %v, %v; want 5m", dur, err)
	}
	if dur, err := d0.DebounceDuration(); err != nil || dur != 3*time.Second {
		t.Errorf("Dirs[0].DebounceDuration() = %v, %v; want 3s", dur, err)
	}

	d1 := cfg.Dirs[1]
	if got := cfg.ResolveDirRemotePath(d1); got != "/custom/photos" {
		t.Errorf("ResolveDirRemotePath(d1) = %q, want /custom/photos", got)
	}
	if d1.EffectiveSkipHidden() || d1.EffectiveWatch() {
		t.Errorf("Dirs[1] skipHidden/watch = %v/%v, want false/false", d1.EffectiveSkipHidden(), d1.EffectiveWatch())
	}
}

func TestLoadFileAndExampleConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// 不存在的文件必须显式返回错误，禁止静默 fallback。
	if _, err := config.Load(filepath.Join(home, "missing.json")); err == nil {
		t.Fatal("Load(missing) succeeded, want error")
	}

	// 验证仓库根目录的 config.example.json 能通过严格解析与校验。
	examplePath := filepath.Join("..", "..", "config.example.json")
	cfg, err := config.Load(examplePath)
	if err != nil {
		t.Fatalf("Load(%s) failed: %v", examplePath, err)
	}
	if len(cfg.Dirs) != 1 || cfg.Dirs[0].Tenant != "main" {
		t.Fatalf("example config dirs = %+v, want 1 dir in tenant main", cfg.Dirs)
	}
	mainBaidu, ok := cfg.Tenants["main"]
	if !ok {
		t.Fatalf("example config missing tenant 'main'")
	}
	if mainBaidu.Baidu.RemoteRoot != "/dav" {
		t.Fatalf("example config RemoteRoot = %q, want /dav", mainBaidu.Baidu.RemoteRoot)
	}
	if mainBaidu.Baidu.EffectiveUseOnlineAPI() {
		t.Fatalf("example config should default useOnlineAPI=false")
	}
	if mainBaidu.Baidu.ClientID != config.DefaultBaiduClientID {
		t.Fatalf("example config ClientID = %q, want default", mainBaidu.Baidu.ClientID)
	}

	// 验证使用 $HOME/... 传入 Load 路径本身。
	cfgPath := filepath.Join(home, "mycfg.json")
	if err := os.WriteFile(cfgPath, []byte(`{"server":{"hostname":"box"},"tenants":{"main":{"baidu":{}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load("$HOME/mycfg.json")
	if err != nil {
		t.Fatalf("Load($HOME/mycfg.json) failed: %v", err)
	}
	if loaded.Server.Hostname != "box" {
		t.Errorf("Hostname = %q, want box", loaded.Server.Hostname)
	}
}

func TestParseValidationErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := []struct {
		name    string
		jsonc   string
		wantErr string
	}{
		{
			name:    "unterminated block comment",
			jsonc:   `{ /* broken `,
			wantErr: "unterminated block comment",
		},
		{
			name:    "unknown field rejected",
			jsonc:   `{"unknownField": 123}`,
			wantErr: "unknown field",
		},
		{
			name:    "legacy top-level baidu strictly rejected",
			jsonc:   `{"baidu":{"remoteRoot":"/dav"},"dirs":[]}`,
			wantErr: `unknown field "baidu"`,
		},
		{
			name:    "missing tenants rejected",
			jsonc:   `{"server":{"hostname":"box"}}`,
			wantErr: "tenants must not be empty",
		},
		{
			name:    "empty tenants map rejected",
			jsonc:   `{"tenants":{}}`,
			wantErr: "tenants must not be empty",
		},
		{
			name:    "tenant name with slash rejected",
			jsonc:   `{"tenants":{"a/b":{"baidu":{}}}}`,
			wantErr: "must match",
		},
		{
			name:    "tenant name with colon rejected",
			jsonc:   `{"tenants":{"baidu:main":{"baidu":{}}}}`,
			wantErr: "must match",
		},
		{
			name:    "tenant name with dotdot rejected",
			jsonc:   `{"tenants":{"a..b":{"baidu":{}}}}`,
			wantErr: "must not contain '..'",
		},
		{
			name:    "tenant name leading hyphen rejected",
			jsonc:   `{"tenants":{"-main":{"baidu":{}}}}`,
			wantErr: "must match",
		},
		{
			name:    "tenant name with whitespace rejected",
			jsonc:   `{"tenants":{"my main":{"baidu":{}}}}`,
			wantErr: "must match",
		},
		{
			name:    "username without password",
			jsonc:   `{"server":{"username":"ray"},"tenants":{"main":{"baidu":{}}}}`,
			wantErr: "server.password is required",
		},
		{
			name:    "password without username",
			jsonc:   `{"server":{"password":"secret"},"tenants":{"main":{"baidu":{}}}}`,
			wantErr: "server.username is required",
		},
		{
			name:    "davPrefix missing leading slash",
			jsonc:   `{"server":{"davPrefix":"dav"},"tenants":{"main":{"baidu":{}}}}`,
			wantErr: "server.davPrefix",
		},
		{
			name:    "remoteRoot missing leading slash",
			jsonc:   `{"tenants":{"main":{"baidu":{"remoteRoot":"dav"}}}}`,
			wantErr: "tenants.main.baidu.remoteRoot",
		},
		{
			name:    "offline api missing clientSecret",
			jsonc:   `{"tenants":{"main":{"baidu":{"useOnlineAPI":false,"clientID":"cid"}}}}`,
			wantErr: "clientSecret",
		},
		{
			name:    "offline api missing clientID",
			jsonc:   `{"tenants":{"main":{"baidu":{"useOnlineAPI":false,"clientSecret":"sec"}}}}`,
			wantErr: "clientID",
		},
		{
			name:    "default offline mode partial clientID rejected",
			jsonc:   `{"tenants":{"main":{"baidu":{"clientID":"cid"}}}}`,
			wantErr: "clientSecret",
		},
		{
			name:    "invalid onlineAPIURL",
			jsonc:   `{"tenants":{"main":{"baidu":{"useOnlineAPI":true,"onlineAPIURL":"ftp://bad.host/x"}}}}`,
			wantErr: "onlineAPIURL",
		},
		{
			name:    "negative partSizeMB",
			jsonc:   `{"tenants":{"main":{"baidu":{"partSizeMB":-1}}}}`,
			wantErr: "partSizeMB",
		},
		{
			name:    "dir missing tenant even with single tenant",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"localPath":"/tmp/a"}]}`,
			wantErr: "dirs[0].tenant is required",
		},
		{
			name:    "dir references undefined tenant",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"ghost","localPath":"/tmp/a"}]}`,
			wantErr: `is not defined in tenants`,
		},
		{
			name:    "dir missing localPath",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","name":"empty"}]}`,
			wantErr: "localPath is required",
		},
		{
			name:    "dir relative localPath",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"relative/dir"}]}`,
			wantErr: "must be an absolute path",
		},
		{
			name:    "unexpanded other env var rejected",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"$OTHER/notes"}]}`,
			wantErr: "must be an absolute path",
		},
		{
			name:    "dir remotePath missing leading slash",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","remotePath":"a"}]}`,
			wantErr: "must start with '/'",
		},
		{
			name:    "unsupported plugin",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","plugins":["zip"]}]}`,
			wantErr: "unsupported plugin",
		},
		{
			name:    "conflicting enc plugins",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","plugins":["enc","archive+enc"]}]}`,
			wantErr: "cannot combine",
		},
		{
			name:    "legacy gpg plugin rejected with hint",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","plugins":["gpg"]}]}`,
			wantErr: "was removed, use",
		},
		{
			name:    "invalid encryption key format",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"encryption":{"key":"not-base64!!"},"dirs":[{"tenant":"main","localPath":"/tmp/a","plugins":["enc"]}]}`,
			wantErr: "encryption.key",
		},
		{
			name: "duplicate localPath across different tenants rejected",
			jsonc: `{
				"tenants":{"main":{"baidu":{}},"work":{"baidu":{}}},
				"dirs":[
					{"tenant":"main","localPath":"/tmp/shared"},
					{"tenant":"work","localPath":"/tmp/shared"}
				]
			}`,
			wantErr: "duplicates dirs[0]",
		},
		{
			name: "duplicate dir remote path within same tenant rejected",
			jsonc: `{
				"tenants":{"main":{"baidu":{}}},
				"dirs":[
					{"tenant":"main","localPath":"/tmp/a","remotePath":"/dup"},
					{"tenant":"main","localPath":"/tmp/b","remotePath":"/dup"}
				]
			}`,
			wantErr: "conflicts",
		},
		{
			name: "duplicate effective dir name within same tenant rejected",
			jsonc: `{
				"tenants":{"main":{"baidu":{}}},
				"dirs":[
					{"tenant":"main","localPath":"/tmp/a/notes"},
					{"tenant":"main","localPath":"/tmp/b/notes"}
				]
			}`,
			wantErr: "effective name",
		},
		{
			name:    "dir name contains slash",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","name":"a/b","localPath":"/tmp/a"}]}`,
			wantErr: "must not contain '/'",
		},
		{
			name:    "invalid interval",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","interval":"0s"}]}`,
			wantErr: "must be positive",
		},
		{
			name:    "invalid debounce",
			jsonc:   `{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"/tmp/a","debounce":"-1s"}]}`,
			wantErr: "must be non-negative",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.jsonc))
			if err == nil {
				t.Fatalf("Parse() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestMultiTenantSameNameAndRemotePathAllowedAcrossTenants(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	raw := `{
		"tenants": {
			"main": {"baidu": {}},
			"work_01.a-b": {"baidu": {}}
		},
		"dirs": [
			{"tenant": "main", "name": "notes", "localPath": "/tmp/a/notes", "remotePath": "/shared/notes"},
			{"tenant": "work_01.a-b", "name": "notes", "localPath": "/tmp/b/notes", "remotePath": "/shared/notes"}
		]
	}`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	if len(cfg.Dirs) != 2 {
		t.Fatalf("Dirs len = %d, want 2", len(cfg.Dirs))
	}
}

func TestOfflineAPIModeValid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	raw := `{
		"tenants": {
			"main": {
				"baidu": {
					"useOnlineAPI": false,
					"clientID": "app-id",
					"clientSecret": "app-secret",
					"partSizeMB": 16,
					"uploadThread": 4,
					"tpsLimit": 5
				}
			}
		}
	}`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	b := cfg.Tenants["main"].Baidu
	if b.EffectiveUseOnlineAPI() {
		t.Fatal("EffectiveUseOnlineAPI() = true, want false")
	}
	if b.PartSizeMB != 16 || b.UploadThread != 4 || b.TPSLimit != 5 {
		t.Fatalf("unexpected baidu numeric config: %+v", b)
	}
}

func TestSameBasenameAllowedWithExplicitName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	raw := `{
		"tenants": {"main": {"baidu": {}}},
		"dirs": [
			{"tenant": "main", "localPath": "/tmp/a/notes"},
			{"tenant": "main", "name": "notes-b", "localPath": "/tmp/b/notes"}
		]
	}`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	if cfg.Dirs[0].EffectiveName() != "notes" || cfg.Dirs[1].EffectiveName() != "notes-b" {
		t.Fatalf("unexpected effective names: %q, %q", cfg.Dirs[0].EffectiveName(), cfg.Dirs[1].EffectiveName())
	}
}

func TestOnlineAPIModeExplicitTrue(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	raw := `{
		"tenants": {
			"main": {
				"baidu": {
					"useOnlineAPI": true,
					"onlineAPIURL": "https://api.oplist.org/baiduyun/renewapi"
				}
			}
		}
	}`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	b := cfg.Tenants["main"].Baidu
	if !b.EffectiveUseOnlineAPI() {
		t.Fatal("EffectiveUseOnlineAPI() = false, want true")
	}
	if b.ClientID != "" || b.ClientSecret != "" {
		t.Fatalf("online mode should not inject default client credentials, got %q / %q", b.ClientID, b.ClientSecret)
	}
}

func TestLoadOrBootstrap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// 1. 显式传入不存在的自定义路径时，严禁自动创建，必须返回错误。
	customMissing := filepath.Join(home, "custom", "missing.json")
	if _, err := config.LoadOrBootstrap(customMissing, "main"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadOrBootstrap(customMissing) err = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(customMissing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("customMissing should not be created, stat err = %v", err)
	}

	// 2. bootstrap 阶段非法租户名必须显式报错且不创建配置文件。
	if _, err := config.LoadOrBootstrap("", ""); err == nil {
		t.Fatal("LoadOrBootstrap(\"\", \"\") succeeded, want error")
	}
	if _, err := config.LoadOrBootstrap("", "bad/tenant"); err == nil {
		t.Fatal("LoadOrBootstrap(\"\", \"bad/tenant\") succeeded, want error")
	}
	defPath := config.DefaultPath()
	if _, err := os.Stat(defPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default config should not be created on invalid tenant, stat err = %v", err)
	}

	// 3. cfgPath 为空且默认配置不存在时，自动创建父目录（0700）与最小多租户配置文件（0600）。
	cfg, err := config.LoadOrBootstrap("", "main")
	if err != nil {
		t.Fatalf("LoadOrBootstrap(\"\", \"main\") failed: %v", err)
	}
	info, err := os.Stat(defPath)
	if err != nil {
		t.Fatalf("Stat(%s) failed: %v", defPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("bootstrapped config perm = %o, want 0600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(defPath))
	if err != nil {
		t.Fatalf("Stat(config dir) failed: %v", err)
	}
	if dirPerm := dirInfo.Mode().Perm(); dirPerm != 0o700 {
		t.Fatalf("bootstrapped config dir perm = %o, want 0700", dirPerm)
	}
	mainTC, ok := cfg.Tenants["main"]
	if !ok {
		t.Fatalf("bootstrapped config missing tenant 'main': %+v", cfg.Tenants)
	}
	if mainTC.Baidu.RemoteRoot != "/dav" {
		t.Fatalf("bootstrapped RemoteRoot = %q, want /dav", mainTC.Baidu.RemoteRoot)
	}
	if mainTC.Baidu.EffectiveUseOnlineAPI() {
		t.Fatal("bootstrapped EffectiveUseOnlineAPI() = true, want false")
	}
	if mainTC.Baidu.ClientID != config.DefaultBaiduClientID || mainTC.Baidu.ClientSecret != config.DefaultBaiduClientSecret {
		t.Fatalf("bootstrapped credentials mismatch: %q / %q", mainTC.Baidu.ClientID, mainTC.Baidu.ClientSecret)
	}

	// 4. 默认文件已存在时，再次调用不得覆盖已有配置内容。
	customContent := `{"server":{"hostname":"kept-host"},"tenants":{"main":{"baidu":{"useOnlineAPI":false}}}}`
	if err := os.WriteFile(defPath, []byte(customContent), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedAgain, err := config.LoadOrBootstrap("", "other")
	if err != nil {
		t.Fatalf("second LoadOrBootstrap(\"\") failed: %v", err)
	}
	if loadedAgain.Server.Hostname != "kept-host" {
		t.Fatalf("existing config was overwritten: hostname = %q, want kept-host", loadedAgain.Server.Hostname)
	}
}

func TestCacheAndServerDefaultsAndValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// 1. 默认值：ignoreAppleJunk=true，readOnly=false，dirCacheTTL=20s，cache.dir 自动展开。
	cfg, err := config.Parse([]byte(`{"tenants":{"main":{"baidu":{}}}}`))
	if err != nil {
		t.Fatalf("Parse minimal failed: %v", err)
	}
	if cfg.Server.ReadOnly {
		t.Fatal("default Server.ReadOnly = true, want false")
	}
	if !cfg.Server.EffectiveIgnoreAppleJunk() {
		t.Fatal("default EffectiveIgnoreAppleJunk() = false, want true")
	}
	if got := cfg.Cache.EffectiveDirCacheTTL(); got != 20*time.Second {
		t.Fatalf("default EffectiveDirCacheTTL() = %v, want 20s", got)
	}
	wantDir := filepath.Join(home, ".cache", "omni-dav", "read-cache")
	if cfg.Cache.Dir != wantDir {
		t.Fatalf("default Cache.Dir = %q, want %q", cfg.Cache.Dir, wantDir)
	}

	// 2. 开启 maxSizeMB 但未填 maxFileSizeMB 时，自动取 min(64, maxSizeMB)。
	cfgSmall, err := config.Parse([]byte(`{
		"server": {"readOnly": true, "ignoreAppleJunk": false},
		"cache": {"maxSizeMB": 32, "dirCacheTTL": "0s"},
		"tenants": {"main": {"baidu": {}}}
	}`))
	if err != nil {
		t.Fatalf("Parse custom cache failed: %v", err)
	}
	if !cfgSmall.Server.ReadOnly || cfgSmall.Server.EffectiveIgnoreAppleJunk() {
		t.Fatalf("unexpected server flags: readOnly=%v ignoreAppleJunk=%v", cfgSmall.Server.ReadOnly, cfgSmall.Server.EffectiveIgnoreAppleJunk())
	}
	if cfgSmall.Cache.MaxFileSizeMB != 32 {
		t.Fatalf("MaxFileSizeMB = %d, want 32", cfgSmall.Cache.MaxFileSizeMB)
	}
	if got := cfgSmall.Cache.EffectiveDirCacheTTL(); got != 0 {
		t.Fatalf("EffectiveDirCacheTTL() = %v, want 0", got)
	}

	// 3. 非法配置必须显式拒绝。
	badCases := []string{
		`{"cache":{"maxSizeMB":-1},"tenants":{"main":{"baidu":{}}}}`,
		`{"cache":{"maxSizeMB":100,"maxFileSizeMB":200},"tenants":{"main":{"baidu":{}}}}`,
		`{"cache":{"dirCacheTTL":"not-a-duration"},"tenants":{"main":{"baidu":{}}}}`,
		`{"cache":{"dirCacheTTL":"-5s"},"tenants":{"main":{"baidu":{}}}}`,
	}
	for _, raw := range badCases {
		if _, err := config.Parse([]byte(raw)); err == nil {
			t.Fatalf("Parse(%s) succeeded, want validation error", raw)
		}
	}
}
