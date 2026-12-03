package cryptox

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := ParseKey(GenerateKey())
	if err != nil {
		t.Fatalf("ParseKey(GenerateKey()) failed: %v", err)
	}
	return key
}

func TestParseKeyRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"not base64", "not-base64!!"},
		{"wrong length", "dG9vc2hvcnQ="},
		{"empty", ""},
	}
	for _, c := range cases {
		if _, err := ParseKey(c.in); err == nil {
			t.Errorf("%s: ParseKey(%q) should fail", c.name, c.in)
		}
	}
}

func TestRoundTripMultiChunk(t *testing.T) {
	key := testKey(t)
	// 3.5 个块的明文，覆盖跨块边界、满块末帧与余块末帧三类情况。
	plain := make([]byte, ChunkSize*3+1024)
	if _, err := rand.Read(plain); err != nil {
		t.Fatalf("rand: %v", err)
	}

	var cipher bytes.Buffer
	n, err := EncryptStream(&cipher, bytes.NewReader(plain), key)
	if err != nil {
		t.Fatalf("EncryptStream: %v", err)
	}
	// 头 16 + 3 个整帧 * (4 + 65536 + 16) + 末帧 (4 + 1024 + 16)。
	if n != int64(16+3*(4+ChunkSize+16)+4+1024+16) {
		t.Fatalf("ciphertext size = %d, want %d", n, 16+3*(4+ChunkSize+16)+4+1024+16)
	}

	var out bytes.Buffer
	if err := DecryptStream(&out, bytes.NewReader(cipher.Bytes()), key); err != nil {
		t.Fatalf("DecryptStream: %v", err)
	}
	if !bytes.Equal(out.Bytes(), plain) {
		t.Fatal("roundtrip mismatch")
	}
}

func TestRoundTripEmptyAndSmall(t *testing.T) {
	key := testKey(t)
	for _, plain := range [][]byte{nil, []byte("x"), []byte(strings.Repeat("a", ChunkSize))} {
		var cipher bytes.Buffer
		if _, err := EncryptStream(&cipher, bytes.NewReader(plain), key); err != nil {
			t.Fatalf("EncryptStream: %v", err)
		}
		var out bytes.Buffer
		if err := DecryptStream(&out, bytes.NewReader(cipher.Bytes()), key); err != nil {
			t.Fatalf("DecryptStream: %v", err)
		}
		if !bytes.Equal(out.Bytes(), plain) {
			t.Fatalf("roundtrip mismatch for len=%d", len(plain))
		}
	}
}

func TestWrongKeyFailsFingerprint(t *testing.T) {
	var cipher bytes.Buffer
	if _, err := EncryptStream(&cipher, strings.NewReader("secret"), testKey(t)); err != nil {
		t.Fatalf("EncryptStream: %v", err)
	}
	var out bytes.Buffer
	err := DecryptStream(&out, bytes.NewReader(cipher.Bytes()), testKey(t))
	if err == nil || !strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("expected fingerprint mismatch error, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("wrong-key decrypt must not emit plaintext, got %d bytes", out.Len())
	}
}

func TestTamperedChunkFails(t *testing.T) {
	key := testKey(t)
	plain := make([]byte, ChunkSize*2+64)
	var cipher bytes.Buffer
	if _, err := EncryptStream(&cipher, bytes.NewReader(plain), key); err != nil {
		t.Fatalf("EncryptStream: %v", err)
	}

	data := cipher.Bytes()
	// 篡改第二帧密文中的一个字节。
	data[16+4+ChunkSize+16+4+100] ^= 0xFF
	var out bytes.Buffer
	err := DecryptStream(&out, bytes.NewReader(data), key)
	if err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("expected auth failure, got %v", err)
	}
}

func TestTruncatedStreamDetected(t *testing.T) {
	key := testKey(t)
	plain := make([]byte, ChunkSize*2+64)
	var cipher bytes.Buffer
	if _, err := EncryptStream(&cipher, bytes.NewReader(plain), key); err != nil {
		t.Fatalf("EncryptStream: %v", err)
	}

	// 在帧边界处截断（去掉末帧），解密方必须发现没有末帧标志而非静默成功。
	data := cipher.Bytes()
	boundary := 16 + 2*(4+ChunkSize+16)
	var out bytes.Buffer
	err := DecryptStream(&out, bytes.NewReader(data[:boundary]), key)
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("expected ErrTruncated, got %v", err)
	}
	// 完整解密前半段明文应当与原文一致（认证加密按帧校验，截断前的帧仍然有效）。
	if !bytes.Equal(out.Bytes(), plain[:ChunkSize*2]) {
		t.Fatal("prefix plaintext mismatch after truncation")
	}

	// 帧内截断同样必须显式报错，绝不静默输出完整明文。
	var out2 bytes.Buffer
	if err := DecryptStream(&out2, bytes.NewReader(data[:boundary-100]), key); err == nil {
		t.Fatal("mid-frame truncation must fail explicitly")
	}
}

func TestBadMagicRejected(t *testing.T) {
	var out bytes.Buffer
	err := DecryptStream(&out, strings.NewReader("garbage-not-encrypted"), testKey(t))
	if err == nil || !strings.Contains(err.Error(), "bad magic") {
		t.Fatalf("expected bad magic error, got %v", err)
	}
}

func TestEncryptRejectsBadKey(t *testing.T) {
	if _, err := EncryptStream(io.Discard, strings.NewReader("x"), []byte("short")); !errors.Is(err, ErrKeySize) {
		t.Fatalf("expected ErrKeySize, got %v", err)
	}
	if err := DecryptStream(io.Discard, strings.NewReader("x"), []byte("short")); !errors.Is(err, ErrKeySize) {
		t.Fatalf("expected ErrKeySize, got %v", err)
	}
}
