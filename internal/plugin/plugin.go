package plugin

import (
	"context"
	"fmt"
	"io"
	"strings"
)

const (
	// ModeFileEnc 表示逐文件分块 AES-256-GCM 流式加密的模式。
	ModeFileEnc = "enc"
	// ModeArchiveEnc 表示按目录打包为 tar.gz 后再分块加密的模式。
	ModeArchiveEnc = "archive+enc"
)

// TransformPlugin 定义文件上传前的内容转换插件接口。
// OpenStream 返回的 ReadCloser 若底层为 *os.File，可同时满足下游驱动的 ReaderAt/Seeker 以避免二次落盘。
type TransformPlugin interface {
	Name() string
	RemoteName(relPath string) string
	OpenStream(ctx context.Context, srcPath string) (io.ReadCloser, int64, func(), error)
}

// legacyPlugins 记录已下线的 GPG 插件名到新名映射，仅用于给出可操作的迁移提示。
var legacyPlugins = map[string]string{
	"gpg":         ModeFileEnc,
	"archive+gpg": ModeArchiveEnc,
}

// ValidatePluginNames 校验目录配置中的插件名称组合是否合法。
// 提前拒绝未知插件或冲突组合，避免在后台同步时静默忽略或产生双重加密歧义。
func ValidatePluginNames(names []string) error {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if repl, legacy := legacyPlugins[name]; legacy {
			return fmt.Errorf("plugin %q was removed, use %q instead", raw, repl)
		}
		if name != ModeFileEnc && name != ModeArchiveEnc {
			return fmt.Errorf("unknown plugin %q", raw)
		}
		if seen[name] {
			return fmt.Errorf("duplicate plugin %q", name)
		}
		seen[name] = true
	}
	if seen[ModeFileEnc] && seen[ModeArchiveEnc] {
		return fmt.Errorf("plugins %q and %q cannot be combined", ModeFileEnc, ModeArchiveEnc)
	}
	return nil
}

// BuildPlugins 根据插件名称列表构建对应实例，配置非法时显式返回错误。
func BuildPlugins(names []string, opts EncOptions) ([]TransformPlugin, error) {
	if err := ValidatePluginNames(names); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	out := make([]TransformPlugin, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		switch name {
		case ModeFileEnc:
			p, err := NewEncPlugin(opts)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		case ModeArchiveEnc:
			p, err := NewArchiveEncPlugin(opts)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}
	return out, nil
}
