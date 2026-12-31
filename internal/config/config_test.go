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

func TestS3ConfigDefaultsAndParsing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TEST_S3_AK", "ak-from-env")
	t.Setenv("TEST_S3_SK", "sk-from-env")

	raw := `{
		"tenants": {
			"r2": {
				"s3": {
					"endpoint": "https://example.r2.cloudflarestorage.com/",
					"accessKey": "${TEST_S3_AK}",
					"secretKey": "${TEST_S3_SK}"
				}
			},
			"lan": {
				"readOnly": true,
				"s3": {
					"endpoint": "http://192.168.1.10:9000",
					"accessKey": "literal-ak",
					"secretKey": "literal-sk",
					"region": "cn-home-1",
					"bucket": "photos",
					"prefix": "/2026/archive/",
					"pathStyle": true,
					"insecureSkipVerify": true,
					"connectTimeout": "2s",
					"responseHeaderTimeout": "10s",
					"cooldownInitial": "15s",
					"cooldownMax": "2m",
					"failureThreshold": 2,
					"partSizeMB": 32,
					"uploadThread": 4
				}
			},
			"main": {
				"readOnly": true,
				"baidu": {}
			}
		}
	}`

	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() unexpected error: %v", err)
	}

	// 验证 ProviderType 与多桶默认配置。
	r2 := cfg.Tenants["r2"]
	if r2.ProviderType() != "s3" {
		t.Fatalf("r2.ProviderType() = %q, want s3", r2.ProviderType())
	}
	if r2.ReadOnly {
		t.Fatal("r2.ReadOnly = true, want false by default")
	}
	if r2.S3 == nil {
		t.Fatal("r2.S3 is nil")
	}
	if r2.S3.Endpoint != "https://example.r2.cloudflarestorage.com" {
		t.Errorf("r2.Endpoint = %q, want trimmed trailing slash", r2.S3.Endpoint)
	}
	if r2.S3.AccessKey != "ak-from-env" || r2.S3.SecretKey != "sk-from-env" {
		t.Errorf("r2 credentials = %q/%q, want ak-from-env/sk-from-env", r2.S3.AccessKey, r2.S3.SecretKey)
	}
	if r2.S3.EffectiveRegion() != "us-east-1" {
		t.Errorf("r2.EffectiveRegion() = %q, want us-east-1", r2.S3.EffectiveRegion())
	}
	if r2.S3.Bucket != "" || r2.S3.Prefix != "" {
		t.Errorf("r2 bucket/prefix = %q/%q, want empty", r2.S3.Bucket, r2.S3.Prefix)
	}
	if r2.S3.PathStyle != nil {
		t.Errorf("r2.PathStyle = %v, want nil (auto)", *r2.S3.PathStyle)
	}
	if r2.S3.EffectiveConnectTimeout() != 3*time.Second {
		t.Errorf("r2.EffectiveConnectTimeout() = %v, want 3s", r2.S3.EffectiveConnectTimeout())
	}
	if r2.S3.EffectiveResponseHeaderTimeout() != 15*time.Second {
		t.Errorf("r2.EffectiveResponseHeaderTimeout() = %v, want 15s", r2.S3.EffectiveResponseHeaderTimeout())
	}
	if r2.S3.EffectiveCooldownInitial() != 30*time.Second {
		t.Errorf("r2.EffectiveCooldownInitial() = %v, want 30s", r2.S3.EffectiveCooldownInitial())
	}
	if r2.S3.EffectiveCooldownMax() != 5*time.Minute {
		t.Errorf("r2.EffectiveCooldownMax() = %v, want 5m", r2.S3.EffectiveCooldownMax())
	}
	if r2.S3.EffectiveFailureThreshold() != 1 || r2.S3.EffectivePartSizeMB() != 16 || r2.S3.EffectiveUploadThread() != 3 {
		t.Errorf("r2 defaults mismatch: threshold=%d part=%d thread=%d",
			r2.S3.EffectiveFailureThreshold(), r2.S3.EffectivePartSizeMB(), r2.S3.EffectiveUploadThread())
	}

	// 验证单桶自定义配置、Prefix 规范化与租户级 ReadOnly。
	lan := cfg.Tenants["lan"]
	if !lan.ReadOnly {
		t.Fatal("lan.ReadOnly = false, want true")
	}
	if lan.S3.Prefix != "2026/archive" {
		t.Errorf("lan.S3.Prefix = %q, want 2026/archive", lan.S3.Prefix)
	}
	if lan.S3.PathStyle == nil || !*lan.S3.PathStyle {
		t.Errorf("lan.S3.PathStyle = %v, want true", lan.S3.PathStyle)
	}
	if !lan.S3.InsecureSkipVerify {
		t.Error("lan.S3.InsecureSkipVerify = false, want true")
	}
	if lan.S3.EffectiveConnectTimeout() != 2*time.Second || lan.S3.EffectiveResponseHeaderTimeout() != 10*time.Second {
		t.Errorf("lan timeouts = %v/%v, want 2s/10s", lan.S3.EffectiveConnectTimeout(), lan.S3.EffectiveResponseHeaderTimeout())
	}
	if lan.S3.EffectiveCooldownInitial() != 15*time.Second || lan.S3.EffectiveCooldownMax() != 2*time.Minute {
		t.Errorf("lan cooldowns = %v/%v, want 15s/2m", lan.S3.EffectiveCooldownInitial(), lan.S3.EffectiveCooldownMax())
	}
	if lan.S3.EffectiveFailureThreshold() != 2 || lan.S3.EffectivePartSizeMB() != 32 || lan.S3.EffectiveUploadThread() != 4 {
		t.Errorf("lan numeric config mismatch: %+v", lan.S3)
	}

	mainTC := cfg.Tenants["main"]
	if mainTC.ProviderType() != "baidu" || !mainTC.ReadOnly {
		t.Errorf("main tenant = type:%q readOnly:%v, want baidu/true", mainTC.ProviderType(), mainTC.ReadOnly)
	}

	// 空或双配置 TenantConfig 的 ProviderType 必须返回空串。
	if (config.TenantConfig{}).ProviderType() != "" {
		t.Fatal("empty TenantConfig.ProviderType() must be empty")
	}
	both := config.TenantConfig{Baidu: &config.BaiduConfig{}, S3: &config.S3Config{}}
	if both.ProviderType() != "" {
		t.Fatal("conflicting TenantConfig.ProviderType() must be empty")
	}
}

func TestS3ConfigValidationAndEnvErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EMPTY_S3_KEY", "")

	cases := []struct {
		name    string
		jsonc   string
		wantErr string
	}{
		{
			name:    "tenant missing both baidu and s3",
			jsonc:   `{"tenants":{"main":{}}}`,
			wantErr: "exactly one of baidu or s3",
		},
		{
			name:    "tenant configuring both baidu and s3",
			jsonc:   `{"tenants":{"main":{"baidu":{},"s3":{"endpoint":"https://s3.example.com"}}}}`,
			wantErr: "cannot configure both baidu and s3",
		},
		{
			name:    "s3 missing endpoint",
			jsonc:   `{"tenants":{"s3a":{"s3":{}}}}`,
			wantErr: "endpoint is required",
		},
		{
			name:    "s3 invalid endpoint scheme",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"ftp://s3.example.com"}}}}`,
			wantErr: "must use http or https scheme",
		},
		{
			name:    "s3 unset env var in accessKey",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","accessKey":"${UNSET_S3_AK_999}","secretKey":"sk"}}}}`,
			wantErr: `environment variable "UNSET_S3_AK_999" is unset or empty`,
		},
		{
			name:    "s3 empty env var in secretKey",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","accessKey":"ak","secretKey":"${EMPTY_S3_KEY}"}}}}`,
			wantErr: `environment variable "EMPTY_S3_KEY" is unset or empty`,
		},
		{
			name:    "s3 unterminated env var ref",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","accessKey":"${BROKEN","secretKey":"sk"}}}}`,
			wantErr: "unterminated env var reference",
		},
		{
			name:    "s3 invalid env var name",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","accessKey":"${123BAD}","secretKey":"sk"}}}}`,
			wantErr: "invalid env var name",
		},
		{
			name:    "s3 partial credentials accessKey only",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","accessKey":"ak"}}}}`,
			wantErr: "must both be set or both be empty",
		},
		{
			name:    "s3 prefix without bucket",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","prefix":"docs"}}}}`,
			wantErr: "prefix requires tenants.s3a.s3.bucket",
		},
		{
			name:    "s3 prefix with dotdot",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","bucket":"b1","prefix":"a/../b"}}}}`,
			wantErr: "must not contain '..'",
		},
		{
			name:    "s3 bucket with slash",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","bucket":"a/b"}}}}`,
			wantErr: "must not contain path separators",
		},
		{
			name:    "s3 invalid connectTimeout",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","connectTimeout":"0s"}}}}`,
			wantErr: "connectTimeout",
		},
		{
			name:    "s3 invalid responseHeaderTimeout",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","responseHeaderTimeout":"-1s"}}}}`,
			wantErr: "responseHeaderTimeout",
		},
		{
			name:    "s3 cooldownMax smaller than cooldownInitial",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","cooldownInitial":"1m","cooldownMax":"30s"}}}}`,
			wantErr: "cooldownMax",
		},
		{
			name:    "s3 negative failureThreshold",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","failureThreshold":-1}}}}`,
			wantErr: "failureThreshold",
		},
		{
			name:    "s3 partSizeMB below 5MB",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","partSizeMB":4}}}}`,
			wantErr: "partSizeMB",
		},
		{
			name:    "s3 negative uploadThread",
			jsonc:   `{"tenants":{"s3a":{"s3":{"endpoint":"https://s3.example.com","uploadThread":-2}}}}`,
			wantErr: "uploadThread",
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

func TestCrossPlatformHomePathExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	raw := `{
		"tokenStorePath": "~/tokens.json",
		"statePath": "%USERPROFILE%\\AppData\\Local\\omni-dav\\state.json",
		"cache": {
			"dir": "~\\cache\\omni-dav"
		},
		"tenants": {
			"main": {"baidu": {}}
		},
		"dirs": [
			{"tenant": "main", "name": "d1", "localPath": "$HOME/a/b"},
			{"tenant": "main", "name": "d2", "localPath": "${HOME}/c/d"},
			{"tenant": "main", "name": "d3", "localPath": "~"},
			{"tenant": "main", "name": "d4", "localPath": "%USERPROFILE%\\docs\\notes"},
			{"tenant": "main", "name": "d5", "localPath": "%userprofile%/media"}
		]
	}`

	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}

	wantToken := filepath.Join(home, "tokens.json")
	if cfg.TokenStorePath != wantToken {
		t.Errorf("TokenStorePath = %q, want %q", cfg.TokenStorePath, wantToken)
	}
	wantState := filepath.Join(home, "AppData", "Local", "omni-dav", "state.json")
	if cfg.StatePath != wantState {
		t.Errorf("StatePath = %q, want %q", cfg.StatePath, wantState)
	}
	wantCache := filepath.Join(home, "cache", "omni-dav")
	if cfg.Cache.Dir != wantCache {
		t.Errorf("Cache.Dir = %q, want %q", cfg.Cache.Dir, wantCache)
	}

	wantDirs := []string{
		filepath.Join(home, "a", "b"),
		filepath.Join(home, "c", "d"),
		filepath.Clean(home),
		filepath.Join(home, "docs", "notes"),
		filepath.Join(home, "media"),
	}
	for i, want := range wantDirs {
		if cfg.Dirs[i].LocalPath != want {
			t.Errorf("Dirs[%d].LocalPath = %q, want %q", i, cfg.Dirs[i].LocalPath, want)
		}
	}

	// 验证 ~other/path 不被误展开，按非绝对路径报错。
	if _, err := config.Parse([]byte(`{"tenants":{"main":{"baidu":{}}},"dirs":[{"tenant":"main","localPath":"~other/notes"}]}`)); err == nil {
		t.Fatal("expected error for unexpanded ~other/notes")
	}
}
