package plugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omni-dav/internal/cryptox"
)

func testOpts(t *testing.T) EncOptions {
	t.Helper()
	key, err := cryptox.ParseKey(cryptox.GenerateKey())
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	return EncOptions{Key: key}
}

func TestValidatePluginNames(t *testing.T) {
	if err := ValidatePluginNames([]string{"enc"}); err != nil {
		t.Errorf("enc should be valid: %v", err)
	}
	if err := ValidatePluginNames([]string{"archive+enc"}); err != nil {
		t.Errorf("archive+enc should be valid: %v", err)
	}
	if err := ValidatePluginNames(nil); err != nil {
		t.Errorf("empty should be valid: %v", err)
	}
	if err := ValidatePluginNames([]string{"enc", "archive+enc"}); err == nil {
		t.Error("enc + archive+enc must conflict")
	}
	err := ValidatePluginNames([]string{"gpg"})
	if err == nil || !strings.Contains(err.Error(), "use \"enc\"") {
		t.Fatalf("legacy gpg should error with hint, got %v", err)
	}
}

func TestEncPluginRequiresKey(t *testing.T) {
	if _, err := NewEncPlugin(EncOptions{}); err == nil {
		t.Fatal("empty key must fail plugin construction")
	}
	if _, err := NewEncPlugin(EncOptions{Key: []byte("short")}); err == nil {
		t.Fatal("short key must fail plugin construction")
	}
}

func TestEncPluginRoundTrip(t *testing.T) {
	opts := testOpts(t)
	p, err := NewEncPlugin(opts)
	if err != nil {
		t.Fatalf("NewEncPlugin: %v", err)
	}
	if p.Name() != "enc" {
		t.Fatalf("Name = %q", p.Name())
	}
	if got := p.RemoteName("a/b.txt"); got != "a/b.txt.enc" {
		t.Fatalf("RemoteName = %q", got)
	}

	root := t.TempDir()
	src := filepath.Join(root, "plain.bin")
	plain := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256KiB，跨多个块
	if err := os.WriteFile(src, plain, 0o600); err != nil {
		t.Fatal(err)
	}

	rc, size, cleanup, err := p.OpenStream(context.Background(), src)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer cleanup()
	// 256KiB 恰为 4 个整块，额外追加一个空末帧：16 + 4*(4+块+16) + (4+0+16)。
	if size != int64(16+4*(4+cryptox.ChunkSize+16)+4+16) {
		t.Fatalf("unexpected ciphertext size %d", size)
	}
	f, ok := rc.(interface {
		Seek(int64, int) (int64, error)
	})
	if !ok {
		t.Fatalf("returned reader must stay seekable for provider ReaderAt, got %T", rc)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatalf("seek: %v", err)
	}

	var cipher bytes.Buffer
	if _, err := cipher.ReadFrom(rc); err != nil {
		t.Fatalf("read ciphertext: %v", err)
	}
	var out bytes.Buffer
	if err := cryptox.DecryptStream(&out, bytes.NewReader(cipher.Bytes()), opts.Key); err != nil {
		t.Fatalf("DecryptStream: %v", err)
	}
	if !bytes.Equal(out.Bytes(), plain) {
		t.Fatal("roundtrip mismatch")
	}
}

func TestArchiveEncPluginRoundTrip(t *testing.T) {
	opts := testOpts(t)
	p, err := NewArchiveEncPlugin(opts)
	if err != nil {
		t.Fatalf("NewArchiveEncPlugin: %v", err)
	}
	if got := p.RemoteName(""); got != "archive.tar.gz.enc" {
		t.Fatalf("RemoteName(\"\") = %q", got)
	}
	if got := p.RemoteName("sub/dir"); got != "sub/dir.tar.gz.enc" {
		t.Fatalf("RemoteName = %q", got)
	}

	root := t.TempDir()
	src := filepath.Join(root, "gitea")
	_ = os.MkdirAll(filepath.Join(src, "conf"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "app.ini"), []byte("server=1"), 0o600)
	_ = os.WriteFile(filepath.Join(src, "conf", "app.ini"), []byte("mode=prod"), 0o600)

	rc, size, cleanup, err := p.OpenStream(context.Background(), src)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer cleanup()
	if size <= 0 {
		t.Fatalf("size = %d", size)
	}
	var cipher bytes.Buffer
	if _, err := cipher.ReadFrom(rc); err != nil {
		t.Fatalf("read ciphertext: %v", err)
	}
	var out bytes.Buffer
	if err := cryptox.DecryptStream(&out, bytes.NewReader(cipher.Bytes()), opts.Key); err != nil {
		t.Fatalf("DecryptStream: %v", err)
	}
	// 归档插件产物为 tar.gz，解密后需再解压 tar 才能校验内容。
	gz, err := gzip.NewReader(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gz.Close()
	tarOut, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if !strings.Contains(string(tarOut), "app.ini") || !strings.Contains(string(tarOut), "server=1") {
		t.Fatalf("decrypted tar.gz missing expected entries:\n%s", string(tarOut))
	}
}
