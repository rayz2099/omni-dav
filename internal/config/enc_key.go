package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"omni-dav/internal/cryptox"
)

// keyFieldRe 匹配 encryption 段内的 key 字段；锚定在 "encryption" 标记之后做局部替换，
// 避免对整个 JSONC 文件重序列化而丢失用户注释。
var keyFieldRe = regexp.MustCompile(`"key"\s*:\s*"[^"]*"`)

// UsesEncPlugin 判断是否存在启用了加密插件的目录，用于决定是否需要补齐密钥。
func (c *Config) UsesEncPlugin() bool {
	for _, d := range c.Dirs {
		for _, p := range d.Plugins {
			name := strings.TrimSpace(p)
			if name == "enc" || name == "archive+enc" {
				return true
			}
		}
	}
	return false
}

// EnsureEncryptionKey 在密钥缺失时生成新钥并写回配置文件，返回最终密钥与指纹。
// why: 新节点零手工配置即可启用加密（与 auth 自动 bootstrap 的运维风格一致），
// 但写回动作必须留下醒目指纹日志供备份核查，不允许密钥静默出现。
// 返回的 generated 标记调用方打 WARN 提示用户立即备份。
func EnsureEncryptionKey(cfgPath string) (keyB64 string, fp string, generated bool, err error) {
	path, err := resolveWritablePath(cfgPath)
	if err != nil {
		return "", "", false, err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", false, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return "", "", false, err
	}
	if key := strings.TrimSpace(cfg.Encryption.Key); key != "" {
		parsed, pErr := cryptox.ParseKey(key)
		if pErr != nil {
			return "", "", false, fmt.Errorf("config: encryption.key: %w", pErr)
		}
		return key, cryptox.FingerprintHex(parsed), false, nil
	}

	// 密钥缺失：生成并写回。段不存在走锚点插入；段存在但 key 为空走局部字段填充。
	newKey := cryptox.GenerateKey()
	newRaw, uErr := upsertKeyRaw(raw, newKey)
	if uErr != nil {
		return "", "", false, fmt.Errorf("config: write back encryption key to %s: %w", path, uErr)
	}
	if err := atomicWriteConfig(path, newRaw); err != nil {
		return "", "", false, err
	}
	parsed, _ := cryptox.ParseKey(newKey)
	return newKey, cryptox.FingerprintHex(parsed), true, nil
}

// UpsertEncryptionKey 供 keygen 子命令使用：已有非空密钥时必须 force 才允许替换。
// why: 防止一次误操作换掉仍在云端使用的密钥导致全部 .enc 备份无法解密。
func UpsertEncryptionKey(cfgPath, newKey string, force bool) error {
	if _, pErr := cryptox.ParseKey(newKey); pErr != nil {
		return fmt.Errorf("config: new key invalid: %w", pErr)
	}
	path, err := resolveWritablePath(cfgPath)
	if err != nil {
		return err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return err
	}
	if existing := strings.TrimSpace(cfg.Encryption.Key); existing != "" && !force {
		parsed, _ := cryptox.ParseKey(existing)
		return fmt.Errorf("config: encryption.key already exists (fingerprint %s); pass --force to replace", cryptox.FingerprintHex(parsed))
	}

	newRaw, uErr := upsertKeyRaw(raw, newKey)
	if uErr != nil {
		return fmt.Errorf("config: write back encryption key to %s: %w", path, uErr)
	}
	return atomicWriteConfig(path, newRaw)
}

// resolveWritablePath 解析实际配置文件路径；未显式指定时使用默认路径且文件必须已存在。
func resolveWritablePath(cfgPath string) (string, error) {
	path := strings.TrimSpace(cfgPath)
	if path != "" {
		return path, nil
	}
	def := DefaultPath()
	if def == "" {
		return "", errors.New("config: cannot determine default config path because HOME is unavailable")
	}
	if _, err := os.Stat(def); err != nil {
		return "", fmt.Errorf("config: %s not found; run 'omni-dav auth' to bootstrap first: %w", def, err)
	}
	return def, nil
}

// upsertKeyRaw 将新密钥写入 JSONC 原文的正确位置并保留其余字节（含注释）。
// 段不存在 → 在根对象开头插入完整 encryption 段；
// 段存在 → 仅替换段内 "key" 字段值；找不到可安全替换的位置时显式报错要求手工编辑。
func upsertKeyRaw(raw []byte, keyB64 string) ([]byte, error) {
	stripped, err := stripJSONC(raw)
	if err != nil {
		return nil, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &root); err != nil {
		return nil, fmt.Errorf("decode jsonc: %w", err)
	}

	if _, has := root["encryption"]; !has {
		idx := strings.Index(string(raw), "{")
		if idx < 0 {
			return nil, errors.New("config: cannot locate json root object")
		}
		seg := fmt.Sprintf(`"encryption": { "key": %q },`, keyB64)
		out := make([]byte, 0, len(raw)+len(seg)+2)
		out = append(out, raw[:idx+1]...)
		out = append(out, '\n', ' ', ' ')
		out = append(out, seg...)
		out = append(out, '\n')
		out = append(out, raw[idx+1:]...)
		return out, nil
	}

	encIdx := strings.Index(string(raw), `"encryption"`)
	if encIdx < 0 {
		return nil, errors.New("config: encryption section exists but cannot be located in raw text; 请手工填入 encryption.key")
	}
	region := string(raw[encIdx:])
	loc := keyFieldRe.FindStringIndex(region)
	if loc == nil {
		return nil, errors.New("config: encryption.key field not found; 请手工填入 encryption.key")
	}
	replaced := fmt.Sprintf(`"key": %q`, keyB64)
	out := make([]byte, 0, len(raw)+len(replaced))
	out = append(out, raw[:encIdx+loc[0]]...)
	out = append(out, replaced...)
	out = append(out, raw[encIdx+loc[1]:]...)
	return out, nil
}

// atomicWriteConfig 以临时文件 + rename 原子落盘，固定 0600 权限防止密钥泄露。
func atomicWriteConfig(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("config: create temp for %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	if _, wErr := tmp.Write(data); wErr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: write temp %s: %w", tmpPath, wErr)
	}
	if cErr := tmp.Chmod(0o600); cErr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: chmod temp %s: %w", tmpPath, cErr)
	}
	if cErr := tmp.Close(); cErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: close temp %s: %w", tmpPath, cErr)
	}
	if rErr := os.Rename(tmpPath, path); rErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: rename %s: %w", path, rErr)
	}
	return nil
}
