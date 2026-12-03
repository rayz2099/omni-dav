package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omni-dav/internal/cryptox"
)

// writeCfg 在临时 HOME 下落一份 JSONC 配置并返回路径。
func writeCfg(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEnsureEncryptionKeyInsertAndReuse(t *testing.T) {
	dir := t.TempDir()
	path := writeCfg(t, dir, `{
	// 用户注释必须原样保留
	"tenants": {"main": {"baidu": {"remoteRoot": "/dav"}}},
	"dirs": [{"tenant": "main", "localPath": "/tmp/a", "plugins": ["enc"]}],
	}`)

	key, _, generated, err := EnsureEncryptionKey(path)
	if err != nil {
		t.Fatalf("EnsureEncryptionKey: %v", err)
	}
	if !generated || key == "" {
		t.Fatalf("expected generated key, got %q generated=%v", key, generated)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	// 锚点插入不得破坏既有注释与字段。
	if !strings.Contains(body, "用户注释必须原样保留") {
		t.Fatalf("comment lost after upsert:\n%s", body)
	}
	if !strings.Contains(body, `"encryption": { "key": "`+key+`" }`) {
		t.Fatalf("encryption section missing:\n%s", body)
	}
	// 写回后必须仍是合法 JSONC 且密钥可解析。
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if cfg.Encryption.Key != key {
		t.Fatalf("reparsed key mismatch: %q", cfg.Encryption.Key)
	}

	// 第二次调用应直接复用已写回的密钥，不再生成。
	key2, _, gen2, err := EnsureEncryptionKey(path)
	if err != nil {
		t.Fatalf("second EnsureEncryptionKey: %v", err)
	}
	if gen2 || key2 != key {
		t.Fatalf("expected reuse, got %q generated=%v", key2, gen2)
	}
}

func TestUpsertEncryptionKeyReplaceAndGuard(t *testing.T) {
	dir := t.TempDir()
	path := writeCfg(t, dir, `{"tenants": {"main": {"baidu": {}}}, "encryption": {"key": ""}, "dirs": []}`)

	// 段存在但 key 为空：允许直接填充。
	first := cryptox.GenerateKey()
	if err := UpsertEncryptionKey(path, first, false); err != nil {
		t.Fatalf("fill empty key: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Encryption.Key != first {
		t.Fatalf("filled key mismatch: %q", cfg.Encryption.Key)
	}

	// 已有非空密钥：无 --force 必须拒绝。
	second := cryptox.GenerateKey()
	if err := UpsertEncryptionKey(path, second, false); err == nil {
		t.Fatal("replace without force must fail")
	}
	if err := UpsertEncryptionKey(path, second, true); err != nil {
		t.Fatalf("replace with force: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Encryption.Key != second {
		t.Fatalf("forced key mismatch: %q", cfg.Encryption.Key)
	}
}
