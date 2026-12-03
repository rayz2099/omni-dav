package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omni-dav/internal/cryptox"
	"omni-dav/internal/plugin"
)

// runCryptCmd 以最小依赖驱动 encrypt/decrypt 的核心函数，覆盖文件与目录两种输入。
func TestEncryptDecryptRoundTrip(t *testing.T) {
	key, err := cryptox.ParseKey(cryptox.GenerateKey())
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	var out bytes.Buffer

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.txt"), []byte("beta"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 目录加密：输出根 encrypted/，文件保持原名加 .enc 后缀。
	if err := encryptDir(&out, root, filepath.Join(root, "encrypted"), key, false); err != nil {
		t.Fatalf("encryptDir: %v", err)
	}
	encA := filepath.Join(root, "encrypted", "a.txt.enc")
	encB := filepath.Join(root, "encrypted", "sub", "b.txt.enc")
	for _, p := range []string{encA, encB} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("missing encrypted output %s: %v (out=%s)", p, err, out.String())
		}
	}

	// 目录解密：输出根 decrypted/，文件恢复原名。
	var out2 bytes.Buffer
	if err := decryptDir(&out2, filepath.Join(root, "encrypted"), filepath.Join(root, "decrypted"), key, false); err != nil {
		t.Fatalf("decryptDir: %v", err)
	}
	plainA, err := os.ReadFile(filepath.Join(root, "decrypted", "a.txt"))
	if err != nil || string(plainA) != "alpha" {
		t.Fatalf("decrypted a.txt = %q err=%v", string(plainA), err)
	}
	plainB, err := os.ReadFile(filepath.Join(root, "decrypted", "sub", "b.txt"))
	if err != nil || string(plainB) != "beta" {
		t.Fatalf("decrypted sub/b.txt = %q err=%v", string(plainB), err)
	}

	// 覆盖保护：已存在的输出在非 force 下必须显式拒绝。
	var out3 bytes.Buffer
	err = decryptDir(&out3, filepath.Join(root, "encrypted"), filepath.Join(root, "decrypted"), key, false)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected overwrite rejection, got %v", err)
	}
}

func TestDecryptOneArchiveExtraction(t *testing.T) {
	key, err := cryptox.ParseKey(cryptox.GenerateKey())
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	root := t.TempDir()

	// 用归档插件构造真实的 .tar.gz.enc 样本；源目录名避开解压默认目标名 gitea。
	srcDir := filepath.Join(root, "gitea-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "app.ini"), []byte("server=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	arch, err := plugin.NewArchiveEncPlugin(plugin.EncOptions{Key: key})
	if err != nil {
		t.Fatalf("NewArchiveEncPlugin: %v", err)
	}
	rc, _, cleanup, err := arch.OpenStream(context.Background(), srcDir)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	cipherBytes, err := io.ReadAll(rc)
	cleanup()
	if err != nil {
		t.Fatalf("read archive ciphertext: %v", err)
	}
	encPath := filepath.Join(root, "gitea.tar.gz.enc")
	if err := os.WriteFile(encPath, cipherBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// decryptOne 应解密并展开为同名目录。
	var out bytes.Buffer
	if err := decryptOne(&out, encPath, "", key, false); err != nil {
		t.Fatalf("decryptOne: %v", err)
	}
	plain, err := os.ReadFile(filepath.Join(root, "gitea", "gitea-src", "app.ini"))
	if err != nil || string(plain) != "server=1" {
		t.Fatalf("extracted app.ini = %q err=%v", string(plain), err)
	}
}

func TestResolveKeyPrecedence(t *testing.T) {
	k1 := cryptox.GenerateKey()
	k2 := cryptox.GenerateKey()

	// --key 优先于 --key-file。
	got, err := resolveKey(k1, "", "")
	if err != nil || cryptox.FingerprintHex(got) != cryptox.FingerprintHex(mustParse(t, k1)) {
		t.Fatalf("flag key precedence failed: %v", err)
	}

	kf := filepath.Join(t.TempDir(), "key.b64")
	if err := os.WriteFile(kf, []byte(k2), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = resolveKey("", kf, "")
	if err != nil || cryptox.FingerprintHex(got) != cryptox.FingerprintHex(mustParse(t, k2)) {
		t.Fatalf("key-file precedence failed: %v", err)
	}

	// 多租户配置文件中的顶层 encryption.key 应可被正常解析。
	k3 := cryptox.GenerateKey()
	cfgFile := writeTestMultiTenantConfig(t, map[string]any{
		"main": map[string]any{"baidu": map[string]any{"remoteRoot": "/dav"}},
	}, []any{})
	rawCfg, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	patchedCfg := strings.Replace(string(rawCfg), `"dirs": []`, `"encryption": {"key": "`+k3+`"}, "dirs": []`, 1)
	if err := os.WriteFile(cfgFile, []byte(patchedCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = resolveKey("", "", cfgFile)
	if err != nil || cryptox.FingerprintHex(got) != cryptox.FingerprintHex(mustParse(t, k3)) {
		t.Fatalf("config key resolution failed: %v", err)
	}

	// 三个来源全缺时显式报错，不允许静默运行。
	if _, err := resolveKey("", "", "/nonexistent/config.json"); err == nil {
		t.Fatal("resolveKey must fail when no key source available")
	}
}

func mustParse(t *testing.T, b64 string) []byte {
	t.Helper()
	key, err := cryptox.ParseKey(b64)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
