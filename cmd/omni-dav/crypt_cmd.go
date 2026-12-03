package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"omni-dav/internal/config"
	"omni-dav/internal/cryptox"
)

// loadConfigWithKey 加载配置并处理密钥补齐：加密目录已启用但 encryption.key 缺失时，
// 自动生成新钥写回配置文件并打 WARN 提示备份，随后重新加载。
// why: 新节点零手工即可启用加密；但密钥绝不允许静默出现，指纹与警告必须进日志。
func loadConfigWithKey(cfgPath string, log *slog.Logger) (*config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	if !cfg.UsesEncPlugin() || strings.TrimSpace(cfg.Encryption.Key) != "" {
		return cfg, nil
	}

	_, fp, generated, err := config.EnsureEncryptionKey(cfgPath)
	if err != nil {
		return nil, err
	}
	if generated {
		log.Warn("encryption key auto-generated and written back; BACK IT UP NOW (git-managed config recommended)",
			"fingerprint", fp, "config_hint", "encryption.key")
	}
	return config.Load(cfgPath)
}

// newKeygenCmd 生成新的 32 字节加密密钥并写回配置；已有密钥必须 --force 才允许替换。
func newKeygenCmd(cfgPath *string) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate encryption key and write it into config",
		RunE: func(cmd *cobra.Command, args []string) error {
			newKey := cryptox.GenerateKey()
			if err := config.UpsertEncryptionKey(*cfgPath, newKey, force); err != nil {
				return err
			}
			parsed, _ := cryptox.ParseKey(newKey)
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "encryption key written to config\n")
			fmt.Fprintf(out, "fingerprint: %s\n", cryptox.FingerprintHex(parsed))
			fmt.Fprintln(out, "WARNING: 备份此密钥（配置文件建议纳入 git 托管）；密钥丢失后云端 .enc 文件将永久无法解密。")
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "replace an existing non-empty encryption.key")
	return cmd
}

// keySource 描述 encrypt/decrypt 的取钥优先级：--key > --key-file > 配置文件，全部缺失时显式报错。
func resolveKey(flagKey, keyFile, cfgPath string) ([]byte, error) {
	if trimmed := strings.TrimSpace(flagKey); trimmed != "" {
		return cryptox.ParseKey(trimmed)
	}
	if trimmed := strings.TrimSpace(keyFile); trimmed != "" {
		data, err := os.ReadFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("read key file %s: %w", trimmed, err)
		}
		return cryptox.ParseKey(strings.TrimSpace(string(data)))
	}

	path := strings.TrimSpace(cfgPath)
	if path == "" {
		path = config.DefaultPath()
	}
	if data, err := os.ReadFile(path); err == nil {
		cfg, pErr := config.Parse(data)
		if pErr != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, pErr)
		}
		if key := strings.TrimSpace(cfg.Encryption.Key); key != "" {
			return cryptox.ParseKey(key)
		}
		return nil, fmt.Errorf("encryption.key missing in config %s; use --key/--key-file or run 'omni-dav keygen'", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return nil, errors.New("no encryption key available; use --key <base64>, --key-file <path>, or configure encryption.key")
}

// newEncryptCmd 对本地文件或目录做加密，用于与 decrypt 配对的自测与手动归档。
func newEncryptCmd(cfgPath *string) *cobra.Command {
	var outPath, flagKey, keyFile string
	var force bool

	cmd := &cobra.Command{
		Use:   "encrypt <path>",
		Short: "Encrypt a local file or directory (for testing / manual archive)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := resolveKey(flagKey, keyFile, *cfgPath)
			if err != nil {
				return err
			}
			src := args[0]
			info, err := os.Stat(src)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if info.IsDir() {
				root := strings.TrimSpace(outPath)
				if root == "" {
					root = "encrypted"
				}
				return encryptDir(out, src, root, key, force)
			}
			dst := strings.TrimSpace(outPath)
			if dst == "" {
				dst = src + ".enc"
			}
			if err := encryptFile(src, dst, key, force); err != nil {
				return err
			}
			fmt.Fprintf(out, "encrypted: %s -> %s\n", src, dst)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "output file or directory (default: <path>.enc / ./encrypted)")
	cmd.Flags().StringVar(&flagKey, "key", "", "base64 encryption key, overrides config")
	cmd.Flags().StringVar(&keyFile, "key-file", "", "file containing the base64 key, overrides config")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "overwrite existing output files")
	return cmd
}

// newDecryptCmd 对本地密文文件或目录解密；.tar.gz.enc 自动展开为目录。
func newDecryptCmd(cfgPath *string) *cobra.Command {
	var outPath, flagKey, keyFile string
	var force bool

	cmd := &cobra.Command{
		Use:   "decrypt <path>",
		Short: "Decrypt a local file or directory (.tar.gz.enc is extracted)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := resolveKey(flagKey, keyFile, *cfgPath)
			if err != nil {
				return err
			}
			src := args[0]
			info, err := os.Stat(src)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if info.IsDir() {
				root := strings.TrimSpace(outPath)
				if root == "" {
					root = "decrypted"
				}
				return decryptDir(out, src, root, key, force)
			}
			return decryptOne(out, src, outPath, key, force)
		},
	}
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "output file or directory (default: strip .enc / ./decrypted)")
	cmd.Flags().StringVar(&flagKey, "key", "", "base64 encryption key, overrides config")
	cmd.Flags().StringVar(&keyFile, "key-file", "", "file containing the base64 key, overrides config")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "overwrite existing output files")
	return cmd
}

// decryptOne 解密单个密文；.tar.gz.enc 在目标位置展开为同名目录，普通 .enc 落为去后缀文件。
func decryptOne(out io.Writer, src, outPath string, key []byte, force bool) error {
	if strings.HasSuffix(src, ".tar.gz.enc") {
		dstDir := strings.TrimSpace(outPath)
		if dstDir == "" {
			dstDir = strings.TrimSuffix(src, ".tar.gz.enc")
		}
		if err := ensureAbsent(dstDir, force); err != nil {
			return err
		}
		if err := decryptArchive(src, dstDir, key); err != nil {
			return err
		}
		fmt.Fprintf(out, "decrypted+extracted: %s -> %s\n", src, dstDir)
		return nil
	}
	if !strings.HasSuffix(src, ".enc") {
		return fmt.Errorf("not an encrypted file (expected .enc or .tar.gz.enc suffix): %s", src)
	}
	dst := strings.TrimSpace(outPath)
	if dst == "" {
		dst = strings.TrimSuffix(src, ".enc")
	}
	if err := ensureAbsent(dst, force); err != nil {
		return err
	}
	if err := decryptFile(src, dst, key); err != nil {
		return err
	}
	fmt.Fprintf(out, "decrypted: %s -> %s\n", src, dst)
	return nil
}

// encryptDir 递归加密目录内全部普通文件，输出保持相对路径结构并追加 .enc 后缀。
func encryptDir(out io.Writer, srcDir, outRoot string, key []byte, force bool) error {
	return walkEncryptables(srcDir, func(rel string) error {
		src := filepath.Join(srcDir, filepath.FromSlash(rel))
		dst := filepath.Join(outRoot, filepath.FromSlash(rel)) + ".enc"
		if mkErr := os.MkdirAll(filepath.Dir(dst), 0o755); mkErr != nil {
			return mkErr
		}
		if err := encryptFile(src, dst, key, force); err != nil {
			return err
		}
		fmt.Fprintf(out, "encrypted: %s -> %s\n", src, dst)
		return nil
	})
}

// decryptDir 递归解密目录内全部密文，输出保持相对路径结构与原文件名；非密文文件跳过并列出。
func decryptDir(out io.Writer, srcDir, outRoot string, key []byte, force bool) error {
	skipped := 0
	err := walkEncryptables(srcDir, func(rel string) error {
		src := filepath.Join(srcDir, filepath.FromSlash(rel))
		if strings.HasSuffix(rel, ".tar.gz.enc") {
			dstDir := filepath.Join(outRoot, filepath.FromSlash(strings.TrimSuffix(rel, ".tar.gz.enc")))
			if mkErr := os.MkdirAll(filepath.Dir(dstDir), 0o755); mkErr != nil {
				return mkErr
			}
			if err := ensureAbsent(dstDir, force); err != nil {
				return err
			}
			if err := decryptArchive(src, dstDir, key); err != nil {
				return err
			}
			fmt.Fprintf(out, "decrypted+extracted: %s -> %s\n", src, dstDir)
			return nil
		}
		if !strings.HasSuffix(rel, ".enc") {
			skipped++
			fmt.Fprintf(out, "skipped (not encrypted): %s\n", src)
			return nil
		}
		dst := filepath.Join(outRoot, filepath.FromSlash(strings.TrimSuffix(rel, ".enc")))
		if mkErr := os.MkdirAll(filepath.Dir(dst), 0o755); mkErr != nil {
			return mkErr
		}
		if err := ensureAbsent(dst, force); err != nil {
			return err
		}
		if err := decryptFile(src, dst, key); err != nil {
			return err
		}
		fmt.Fprintf(out, "decrypted: %s -> %s\n", src, dst)
		return nil
	})
	if err != nil {
		return err
	}
	if skipped > 0 {
		fmt.Fprintf(out, "summary: skipped %d non-encrypted file(s)\n", skipped)
	}
	return nil
}

// walkEncryptables 按字典序遍历目录内的普通文件（跳过软链接与 0 字节文件），回调收到 slash 相对路径。
func walkEncryptables(root string, fn func(rel string) error) error {
	return filepath.WalkDir(root, func(cur string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return nil
		}
		rel, rErr := filepath.Rel(root, cur)
		if rErr != nil {
			return rErr
		}
		return fn(filepath.ToSlash(rel))
	})
}

// ensureAbsent 拒绝覆盖既有输出；force 为 true 时改由调用方语义决定后续写路径。
func ensureAbsent(dst string, force bool) error {
	if _, err := os.Lstat(dst); err == nil {
		if !force {
			return fmt.Errorf("output exists (use --force to overwrite): %s", dst)
		}
		if rmErr := os.RemoveAll(dst); rmErr != nil {
			return rmErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// encryptFile 以流式分块加密单个文件；已存在的目标在非 force 下显式拒绝。
func encryptFile(src, dst string, key []byte, force bool) error {
	if err := ensureAbsent(dst, force); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = cryptox.EncryptStream(out, in, key)
	return err
}

// decryptFile 以流式分块解密单个文件到目标路径。
func decryptFile(src, dst string, key []byte) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := ensureParent(dst); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	return cryptox.DecryptStream(out, in, key)
}

// decryptArchive 解密 .tar.gz.enc 并在目标目录展开，拒绝归档内的路径逃逸条目。
func decryptArchive(src, dstDir string, key []byte) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(cryptox.DecryptStream(pw, in, key))
	}()
	defer pr.Close()

	gz, err := gzip.NewReader(pr)
	if err != nil {
		return fmt.Errorf("decrypt archive %s: %w", src, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		clean := filepath.Clean(hdr.Name)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			return fmt.Errorf("tar entry %q escapes output directory, rejected", hdr.Name)
		}
		dst := filepath.Join(dstDir, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := ensureParent(dst); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			// 非普通文件/目录条目（软链接、设备等）一律跳过，解密产物只保留常规内容。
			continue
		}
	}
}

func ensureParent(dst string) error {
	return os.MkdirAll(filepath.Dir(dst), 0o755)
}
