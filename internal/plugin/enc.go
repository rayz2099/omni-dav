package plugin

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"omni-dav/internal/cryptox"
)

// streamBufSize 为流式归档读写复用的固定缓冲区大小，避免大文件整块分配内存。
const streamBufSize = 32 * 1024

// EncOptions 定义对称加密插件的运行参数，与顶层 config 包解耦以便独立测试与复用。
type EncOptions struct {
	// Key 为已解析的 32 字节 AES-256 密钥；为 nil 表示尚未配置（构造插件时显式报错）。
	Key []byte
	// TempDir 为密文临时文件目录；空串交由系统默认临时目录。
	TempDir string
	// Logger 为结构化日志出口，空时使用默认 logger。
	Logger *slog.Logger
	// ShouldExclude 判断归档模式下相对路径是否被目录级排除规则命中。
	ShouldExclude func(relPath string, isDir bool) bool
}

// encRunner 封装两个加密插件共享的“源流 → 分块加密 → 临时密文文件”内核。
type encRunner struct {
	opts EncOptions
	log  *slog.Logger
}

// newEncRunner 构造共享加密内核；密钥缺失或非法时显式失败，绝不以空钥静默加密。
func newEncRunner(opts EncOptions) (*encRunner, error) {
	if len(opts.Key) == 0 {
		return nil, errors.New("encryption key is required (set encryption.key in config or run 'omni-dav keygen')")
	}
	if len(opts.Key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &encRunner{opts: opts, log: logger}, nil
}

// encryptStream 将 src 流式加密落入临时文件，返回可随机读的密文句柄与精确体积。
// why: 下游百度分片上传要求 ReaderAt + 总长，先落临时文件换取 O(1) 内存与随机读能力。
func (r *encRunner) encryptStream(src io.Reader, pattern string) (*os.File, int64, func(), error) {
	tmp, err := os.CreateTemp(r.opts.TempDir, pattern)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create enc temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := sync.OnceFunc(func() {
		if closeErr := tmp.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			r.log.Warn("close enc temp file failed", "path", tmpPath, "err", closeErr)
		}
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			r.log.Warn("remove enc temp file failed", "path", tmpPath, "err", rmErr)
		}
	})

	if _, err := cryptox.EncryptStream(tmp, src, r.opts.Key); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("encrypt stream: %w", err)
	}

	info, err := tmp.Stat()
	if err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("stat enc temp file: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("rewind enc temp file: %w", err)
	}
	return tmp, info.Size(), cleanup, nil
}

// EncPlugin 实现逐文件分块 AES-256-GCM 流式加密插件。
type EncPlugin struct {
	runner *encRunner
}

// NewEncPlugin 创建逐文件加密插件，构造期校验密钥可用性以实现启动即失败。
func NewEncPlugin(opts EncOptions) (*EncPlugin, error) {
	runner, err := newEncRunner(opts)
	if err != nil {
		return nil, err
	}
	return &EncPlugin{runner: runner}, nil
}

// Name 返回插件名称标识。
func (p *EncPlugin) Name() string {
	return ModeFileEnc
}

// RemoteName 为原相对路径追加 .enc 后缀，保持远端文件名可辨识。
func (p *EncPlugin) RemoteName(relPath string) string {
	clean := filepath.ToSlash(relPath)
	return clean + ".enc"
}

// OpenStream 打开本地普通文件并流式加密为临时文件，返回精确密文体积与清理函数。
func (p *EncPlugin) OpenStream(ctx context.Context, srcPath string) (io.ReadCloser, int64, func(), error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("stat source file %q: %w", srcPath, err)
	}
	if info.IsDir() {
		return nil, 0, nil, fmt.Errorf("enc plugin expects file, got directory %q", srcPath)
	}

	f, err := os.Open(srcPath)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("open source file %q: %w", srcPath, err)
	}
	defer f.Close()

	return p.runner.encryptStream(f, "omni-dav-enc-*.enc")
}

// ArchiveEncPlugin 实现按目录打包为 tar.gz 后流式分块加密的插件。
type ArchiveEncPlugin struct {
	runner *encRunner
}

// NewArchiveEncPlugin 创建目录归档并加密插件。
func NewArchiveEncPlugin(opts EncOptions) (*ArchiveEncPlugin, error) {
	runner, err := newEncRunner(opts)
	if err != nil {
		return nil, err
	}
	return &ArchiveEncPlugin{runner: runner}, nil
}

// Name 返回插件名称标识。
func (p *ArchiveEncPlugin) Name() string {
	return ModeArchiveEnc
}

// RemoteName 将目录或子目录相对名映射为 .tar.gz.enc 归档文件名。
func (p *ArchiveEncPlugin) RemoteName(relPath string) string {
	clean := strings.Trim(filepath.ToSlash(relPath), "/")
	if clean == "" || clean == "." {
		return "archive.tar.gz.enc"
	}
	return clean + ".tar.gz.enc"
}

// OpenStream 将目标目录流式打包为 tar.gz 并送入分块加密，全程 O(1) 常驻内存。
func (p *ArchiveEncPlugin) OpenStream(ctx context.Context, srcPath string) (io.ReadCloser, int64, func(), error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("stat archive source %q: %w", srcPath, err)
	}
	if !info.IsDir() {
		return nil, 0, nil, fmt.Errorf("archive+enc plugin expects directory, got file %q", srcPath)
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- writeDirTarGz(ctx, srcPath, pw, p.runner.opts.ShouldExclude)
	}()

	rc, size, cleanup, encErr := p.runner.encryptStream(pr, "omni-dav-arch-*.tar.gz.enc")
	// 加密提前终止时关闭读端，解除写协程的管道阻塞，避免 goroutine 泄漏。
	_ = pr.Close()
	writeErr := <-errCh

	if writeErr != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, 0, nil, fmt.Errorf("archive directory %q: %w", srcPath, writeErr)
	}
	if encErr != nil {
		return nil, 0, nil, encErr
	}
	return rc, size, cleanup, nil
}

// writeDirTarGz 将目录树打包为 tar.gz 写入管道，跳过软链接与默认排除项。
func writeDirTarGz(ctx context.Context, rootDir string, pw *io.PipeWriter, shouldExclude func(string, bool) bool) error {
	gw := gzip.NewWriter(pw)
	tw := tar.NewWriter(gw)
	buf := make([]byte, streamBufSize)
	baseName := filepath.Base(filepath.Clean(rootDir))

	walkErr := filepath.WalkDir(rootDir, func(cur string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type()&os.ModeSymlink != 0 {
			// 软链接可能导致逃逸或循环引用，统一跳过。
			return nil
		}

		relOS, err := filepath.Rel(rootDir, cur)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if rel != "." {
			if isDefaultArchivedExcluded(rel, d.Name(), d.IsDir()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if shouldExclude != nil && shouldExclude(rel, d.IsDir()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}

		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		if rel == "." {
			hdr.Name = baseName + "/"
		} else {
			hdr.Name = path.Join(baseName, rel)
			if info.IsDir() {
				hdr.Name += "/"
			}
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}

		return copyFileToTar(cur, tw, buf)
	})

	closeTarErr := tw.Close()
	closeGzipErr := gw.Close()
	if walkErr == nil {
		walkErr = errors.Join(closeTarErr, closeGzipErr)
	}
	_ = pw.CloseWithError(walkErr)
	return walkErr
}

func copyFileToTar(filePath string, tw *tar.Writer, buf []byte) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.CopyBuffer(tw, f, buf)
	return err
}

func isDefaultArchivedExcluded(rel string, name string, isDir bool) bool {
	if name == ".DS_Store" {
		return true
	}
	if name == ".git" && isDir {
		return true
	}
	return rel == ".git" || strings.HasPrefix(rel, ".git/")
}
