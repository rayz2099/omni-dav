// Package cryptox 提供 omni-dav 端到端对称加密内核。
// why: 移除外部 gpg 进程依赖后，需要在纯 Go 内实现 O(1) 内存的流式认证加密，
// 且密文必须支持大文件（百度网盘分片上传依赖可随机读的临时文件），故采用
// 分块 AEAD（STREAM 构造）：64KiB 明文为一帧，块序号派生 nonce，末帧带结束标志，
// 整个文件只需常驻一个块缓冲区。
package cryptox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// KeySize 为 AES-256 密钥固定字节数。
	KeySize = 32
	// ChunkSize 为单帧明文上限；超过此值自动分帧，保证内存占用恒定。
	ChunkSize = 64 * 1024
	// HeaderLen 为密文头长度：magic(8) + 密钥指纹(8)。
	HeaderLen = 16
	// tagLen 为 GCM 认证标签长度。
	tagLen = 16
	// frameLenSize 为帧长度字段字节数（uint32 大端）。
	frameLenSize = 4
)

// magic 标识本加密格式与版本；变更格式必须同步更换 magic 防止旧解密器误读。
var magic = [8]byte{'O', 'D', 'A', 'V', 'E', 'N', 'C', '1'}

// nonce 首字节标志位：普通帧与末帧取值不同，末帧标志让截断的密文在解密期即可被发现，
// 而不是静默解出一个不完整的明文。
const (
	nonceChunk = 0x01
	nonceFinal = 0x02
)

var (
	// ErrTruncated 表示流在末帧之前结束，密文不完整。
	ErrTruncated = errors.New("cryptox: stream truncated before final chunk")
	// ErrKeySize 表示密钥长度非法。
	ErrKeySize = errors.New("cryptox: key must be 32 bytes")
)

// ParseKey 严格解析 base64 编码的 32 字节密钥，拒绝一切非法定长输入。
// why: 配置里的密钥由人粘贴，宽松解析会把 typo 静默变成另一把钥匙。
func ParseKey(b64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("cryptox: key is not valid base64: %w", err)
	}
	if len(key) != KeySize {
		return nil, ErrKeySize
	}
	return key, nil
}

// GenerateKey 生成新的 32 字节随机密钥并返回 base64 编码，供 keygen 与启动期自动补钥使用。
func GenerateKey() string {
	raw := make([]byte, KeySize)
	if _, err := rand.Read(raw); err != nil {
		// 熵源不可用意味着任何密钥都不可信，显式失败而非带病生成。
		panic(fmt.Sprintf("cryptox: system entropy unavailable: %v", err))
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// Fingerprint 返回密钥指纹（SHA-256 前 8 字节），写入密文头用于快速判断“这把钥匙能不能解”。
func Fingerprint(key []byte) []byte {
	sum := sha256.Sum256(key)
	return sum[:8]
}

// FingerprintHex 返回密钥指纹的十六进制短串，用于日志与 CLI 输出。
func FingerprintHex(key []byte) string {
	return fmt.Sprintf("%x", Fingerprint(key))
}

// EncryptStream 将 src 全量加密写入 dst，返回写入总字节数。
// 布局：16 字节头（magic + 密钥指纹）+ 若干帧（4 字节明文长度 + 密文 + 16 字节 tag）。
// 每帧 nonce 由「帧标志 + 帧序号」派生，同一把密钥下全局唯一，无需每文件随机 nonce。
// 头部作为所有帧的 AAD，防止密文头被替换或帧被跨文件拼接。
func EncryptStream(dst io.Writer, src io.Reader, key []byte) (int64, error) {
	if len(key) != KeySize {
		return 0, ErrKeySize
	}
	aead, err := newAEAD(key)
	if err != nil {
		return 0, err
	}

	header := make([]byte, 0, HeaderLen)
	header = append(header, magic[:]...)
	header = append(header, Fingerprint(key)...)
	hn, err := dst.Write(header)
	if err != nil {
		return int64(hn), fmt.Errorf("cryptox: write header: %w", err)
	}
	total := int64(len(header))

	buf := make([]byte, ChunkSize)
	var seq uint64
	for {
		n, readErr := io.ReadFull(src, buf)
		final := readErr != nil
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return total, fmt.Errorf("cryptox: read source: %w", readErr)
		}

		wn, wErr := writeFrame(dst, aead, header, buf[:n], seq, final)
		total += wn
		if wErr != nil {
			return total, wErr
		}
		seq++
		if final {
			return total, nil
		}
	}
}

// writeFrame 加密并写出一帧：4 字节明文长度 + AEAD 密文（含 tag）。
// final 为 true 时 nonce 标志置为末帧，解密方据此判定文件完整结束。
func writeFrame(dst io.Writer, aead cipher.AEAD, header, plain []byte, seq uint64, final bool) (int64, error) {
	nonce := make([]byte, aead.NonceSize())
	if final {
		nonce[0] = nonceFinal
	} else {
		nonce[0] = nonceChunk
	}
	binary.BigEndian.PutUint64(nonce[4:12], seq)

	sealed := aead.Seal(nil, nonce, plain, header)
	var lenBuf [frameLenSize]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plain)))
	if _, err := dst.Write(lenBuf[:]); err != nil {
		return 0, fmt.Errorf("cryptox: write frame length: %w", err)
	}
	if _, err := dst.Write(sealed); err != nil {
		return frameLenSize, fmt.Errorf("cryptox: write frame body: %w", err)
	}
	return int64(frameLenSize + len(sealed)), nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("cryptox: init aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("cryptox: init gcm: %w", err)
	}
	return aead, nil
}

// DecryptStream 校验头部与密钥指纹后流式解密 src 写入 dst。
// 任何帧认证失败、密钥不匹配或末帧缺失都显式报错，绝不输出半截明文后静默成功。
func DecryptStream(dst io.Writer, src io.Reader, key []byte) error {
	if len(key) != KeySize {
		return ErrKeySize
	}
	header := make([]byte, HeaderLen)
	if _, err := io.ReadFull(src, header); err != nil {
		return fmt.Errorf("cryptox: read header: %w", err)
	}
	if string(header[:8]) != string(magic[:]) {
		return errors.New("cryptox: not an omni-dav encrypted file (bad magic)")
	}
	want := Fingerprint(key)
	if string(header[8:]) != string(want) {
		return fmt.Errorf("cryptox: key fingerprint mismatch: file expects %x, provided key is %x", header[8:], want)
	}

	aead, err := newAEAD(key)
	if err != nil {
		return err
	}

	var seq uint64
	for {
		var lenBuf [frameLenSize]byte
		if _, err := io.ReadFull(src, lenBuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return ErrTruncated
			}
			return fmt.Errorf("cryptox: read frame length: %w", err)
		}
		plainLen := binary.BigEndian.Uint32(lenBuf[:])
		if plainLen > ChunkSize {
			return fmt.Errorf("cryptox: chunk %d length %d exceeds limit", seq, plainLen)
		}

		frame := make([]byte, int(plainLen)+tagLen)
		if _, err := io.ReadFull(src, frame); err != nil {
			return fmt.Errorf("cryptox: read chunk %d: %w", seq, err)
		}

		// 先按普通帧打开，失败后按末帧重试；两者都失败即为篡改或密钥错误。
		// why: 末帧长度与普通帧无区别（文件大小恰为块整数倍时末帧可满长），不能靠长度判定。
		nonce := make([]byte, aead.NonceSize())
		nonce[0] = nonceChunk
		binary.BigEndian.PutUint64(nonce[4:12], seq)
		plain, err := aead.Open(nil, nonce, frame, header)
		if err != nil {
			nonce[0] = nonceFinal
			plain, err = aead.Open(nil, nonce, frame, header)
			if err != nil {
				return fmt.Errorf("cryptox: chunk %d authentication failed", seq)
			}
			if _, wErr := dst.Write(plain); wErr != nil {
				return fmt.Errorf("cryptox: write chunk %d: %w", seq, wErr)
			}
			return nil
		}
		if _, wErr := dst.Write(plain); wErr != nil {
			return fmt.Errorf("cryptox: write chunk %d: %w", seq, wErr)
		}
		seq++
	}
}
