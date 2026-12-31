package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultS3Region 为 S3 签名默认区域；多数自建对象存储（MinIO/Ceph/Garage）不校验真实区域但 SigV4 要求非空。
	DefaultS3Region = "us-east-1"
	// DefaultS3ConnectTimeout 限制内网/跨网 S3 TCP/TLS 建连超时，避免不可达节点拖垮 WebDAV 挂载。
	DefaultS3ConnectTimeout = "3s"
	// DefaultS3ResponseHeaderTimeout 限制 S3 服务端首字节响应超时。
	DefaultS3ResponseHeaderTimeout = "15s"
	// DefaultS3CooldownInitial 为后端触发熔断后的初始退避冷却时长。
	DefaultS3CooldownInitial = "30s"
	// DefaultS3CooldownMax 为熔断器指数退避的最大冷却上限。
	DefaultS3CooldownMax = "5m"
	// DefaultS3FailureThreshold 为触发熔断所需的连续失败次数阈值。
	DefaultS3FailureThreshold = 1
	// DefaultS3PartSizeMB 为 S3 Multipart Upload 默认分片大小（S3 规范要求非末片不小于 5MB）。
	DefaultS3PartSizeMB = 16
	// DefaultS3UploadThread 为 S3 分片并发上传默认协程数。
	DefaultS3UploadThread = 3
)

// envVarNameRe 限制 ${ENV_VAR} 引用仅允许合法环境变量标识符，防止语法错误被静默当作普通字符串。
var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// S3Config 定义 S3 兼容对象存储的连接、凭证、路径风格、分片上传与熔断退避参数。
type S3Config struct {
	Endpoint              string `json:"endpoint"`
	AccessKey             string `json:"accessKey"`
	SecretKey             string `json:"secretKey"`
	Region                string `json:"region"`
	Bucket                string `json:"bucket,omitempty"`
	Prefix                string `json:"prefix,omitempty"`
	PathStyle             *bool  `json:"pathStyle,omitempty"`
	InsecureSkipVerify    bool   `json:"insecureSkipVerify,omitempty"`
	ConnectTimeout        string `json:"connectTimeout,omitempty"`
	ResponseHeaderTimeout string `json:"responseHeaderTimeout,omitempty"`
	CooldownInitial       string `json:"cooldownInitial,omitempty"`
	CooldownMax           string `json:"cooldownMax,omitempty"`
	FailureThreshold      int    `json:"failureThreshold,omitempty"`
	PartSizeMB            int    `json:"partSizeMB,omitempty"`
	UploadThread          int    `json:"uploadThread,omitempty"`
}

// EffectiveRegion 返回生效的区域标识，未配置时使用 DefaultS3Region。
func (s S3Config) EffectiveRegion() string {
	if trimmed := strings.TrimSpace(s.Region); trimmed != "" {
		return trimmed
	}
	return DefaultS3Region
}

// EffectiveFailureThreshold 返回生效的熔断连续失败阈值，未配置时使用 DefaultS3FailureThreshold。
func (s S3Config) EffectiveFailureThreshold() int {
	if s.FailureThreshold <= 0 {
		return DefaultS3FailureThreshold
	}
	return s.FailureThreshold
}

// EffectivePartSizeMB 返回生效的分片上传大小（MB），未配置时使用 DefaultS3PartSizeMB。
func (s S3Config) EffectivePartSizeMB() int {
	if s.PartSizeMB <= 0 {
		return DefaultS3PartSizeMB
	}
	return s.PartSizeMB
}

// EffectiveUploadThread 返回生效的分片并发上传协程数，未配置时使用 DefaultS3UploadThread。
func (s S3Config) EffectiveUploadThread() int {
	if s.UploadThread <= 0 {
		return DefaultS3UploadThread
	}
	return s.UploadThread
}

// ConnectTimeoutDuration 解析 S3 建连超时配置。
func (s S3Config) ConnectTimeoutDuration() (time.Duration, error) {
	return parsePositiveDuration(s.ConnectTimeout, DefaultS3ConnectTimeout, "connectTimeout")
}

// ResponseHeaderTimeoutDuration 解析 S3 首字节响应超时配置。
func (s S3Config) ResponseHeaderTimeoutDuration() (time.Duration, error) {
	return parsePositiveDuration(s.ResponseHeaderTimeout, DefaultS3ResponseHeaderTimeout, "responseHeaderTimeout")
}

// CooldownInitialDuration 解析熔断初始冷却时长。
func (s S3Config) CooldownInitialDuration() (time.Duration, error) {
	return parsePositiveDuration(s.CooldownInitial, DefaultS3CooldownInitial, "cooldownInitial")
}

// CooldownMaxDuration 解析熔断最大冷却时长。
func (s S3Config) CooldownMaxDuration() (time.Duration, error) {
	return parsePositiveDuration(s.CooldownMax, DefaultS3CooldownMax, "cooldownMax")
}

// EffectiveConnectTimeout 返回已校验场景下的生效建连超时。
func (s S3Config) EffectiveConnectTimeout() time.Duration {
	dur, err := s.ConnectTimeoutDuration()
	if err != nil {
		return 3 * time.Second
	}
	return dur
}

// EffectiveResponseHeaderTimeout 返回已校验场景下的生效响应头超时。
func (s S3Config) EffectiveResponseHeaderTimeout() time.Duration {
	dur, err := s.ResponseHeaderTimeoutDuration()
	if err != nil {
		return 15 * time.Second
	}
	return dur
}

// EffectiveCooldownInitial 返回已校验场景下的生效初始熔断冷却时长。
func (s S3Config) EffectiveCooldownInitial() time.Duration {
	dur, err := s.CooldownInitialDuration()
	if err != nil {
		return 30 * time.Second
	}
	return dur
}

// EffectiveCooldownMax 返回已校验场景下的生效最大熔断冷却时长。
func (s S3Config) EffectiveCooldownMax() time.Duration {
	dur, err := s.CooldownMaxDuration()
	if err != nil {
		return 5 * time.Minute
	}
	return dur
}

// applyS3DefaultsAndExpand 为单个 S3 租户填充默认值并严格展开凭证中的 ${ENV_VAR} 引用。
func applyS3DefaultsAndExpand(tenant string, s *S3Config) error {
	prefix := fmt.Sprintf("tenants.%s.s3", tenant)

	s.Endpoint = strings.TrimSpace(s.Endpoint)
	s.Bucket = strings.TrimSpace(s.Bucket)
	s.Prefix = strings.TrimSpace(s.Prefix)

	ak, err := expandEnvStrict(s.AccessKey, prefix+".accessKey")
	if err != nil {
		return err
	}
	s.AccessKey = ak

	sk, err := expandEnvStrict(s.SecretKey, prefix+".secretKey")
	if err != nil {
		return err
	}
	s.SecretKey = sk

	if strings.TrimSpace(s.Region) == "" {
		s.Region = DefaultS3Region
	} else {
		s.Region = strings.TrimSpace(s.Region)
	}
	if strings.TrimSpace(s.ConnectTimeout) == "" {
		s.ConnectTimeout = DefaultS3ConnectTimeout
	}
	if strings.TrimSpace(s.ResponseHeaderTimeout) == "" {
		s.ResponseHeaderTimeout = DefaultS3ResponseHeaderTimeout
	}
	if strings.TrimSpace(s.CooldownInitial) == "" {
		s.CooldownInitial = DefaultS3CooldownInitial
	}
	if strings.TrimSpace(s.CooldownMax) == "" {
		s.CooldownMax = DefaultS3CooldownMax
	}
	if s.FailureThreshold == 0 {
		s.FailureThreshold = DefaultS3FailureThreshold
	}
	if s.PartSizeMB == 0 {
		s.PartSizeMB = DefaultS3PartSizeMB
	}
	if s.UploadThread == 0 {
		s.UploadThread = DefaultS3UploadThread
	}
	return nil
}

// validateS3 校验 S3 后端全部字段合法性，拒绝缺省非法值与不兼容组合。
func validateS3(tenant string, s *S3Config) error {
	prefix := fmt.Sprintf("tenants.%s.s3", tenant)

	if strings.TrimSpace(s.Endpoint) == "" {
		return fmt.Errorf("%s.endpoint is required", prefix)
	}
	if err := validateHTTPURL(s.Endpoint, prefix+".endpoint"); err != nil {
		return err
	}
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")

	akSet := strings.TrimSpace(s.AccessKey) != ""
	skSet := strings.TrimSpace(s.SecretKey) != ""
	if akSet != skSet {
		return fmt.Errorf("%s.accessKey and %s.secretKey must both be set or both be empty", prefix, prefix)
	}

	if strings.TrimSpace(s.Region) == "" {
		return fmt.Errorf("%s.region must not be empty", prefix)
	}

	if s.Bucket != "" && strings.ContainsAny(s.Bucket, "/\\ \t\r\n") {
		return fmt.Errorf("%s.bucket %q must not contain path separators or whitespace", prefix, s.Bucket)
	}

	if s.Prefix != "" {
		if s.Bucket == "" {
			return fmt.Errorf("%s.prefix requires %s.bucket to be set", prefix, prefix)
		}
		if strings.Contains(s.Prefix, "..") {
			return fmt.Errorf("%s.prefix %q must not contain '..'", prefix, s.Prefix)
		}
		// 统一剥离首尾斜杠，使驱动拼接对象 Key 时无需重复判断前导/尾随 '/'。
		s.Prefix = strings.Trim(cleanPOSIXPath(s.Prefix), "/")
	}

	if _, err := s.ConnectTimeoutDuration(); err != nil {
		return fmt.Errorf("%s.%w", prefix, err)
	}
	if _, err := s.ResponseHeaderTimeoutDuration(); err != nil {
		return fmt.Errorf("%s.%w", prefix, err)
	}
	cooldownInit, err := s.CooldownInitialDuration()
	if err != nil {
		return fmt.Errorf("%s.%w", prefix, err)
	}
	cooldownMax, err := s.CooldownMaxDuration()
	if err != nil {
		return fmt.Errorf("%s.%w", prefix, err)
	}
	if cooldownMax < cooldownInit {
		return fmt.Errorf("%s.cooldownMax (%s) must be >= %s.cooldownInitial (%s)", prefix, cooldownMax, prefix, cooldownInit)
	}

	if s.FailureThreshold < 1 {
		return fmt.Errorf("%s.failureThreshold %d must be >= 1", prefix, s.FailureThreshold)
	}
	if s.PartSizeMB < 5 {
		return fmt.Errorf("%s.partSizeMB %d must be >= 5", prefix, s.PartSizeMB)
	}
	if s.UploadThread < 1 {
		return fmt.Errorf("%s.uploadThread %d must be >= 1", prefix, s.UploadThread)
	}
	return nil
}

// expandEnvStrict 严格展开字符串中的 ${ENV_VAR} 引用。
// 若引用的环境变量未定义或值为空，显式返回错误而非静默替换为空串，避免凭证缺失被带入运行时请求。
func expandEnvStrict(raw, field string) (string, error) {
	if !strings.Contains(raw, "${") {
		return raw, nil
	}

	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
			end := strings.IndexByte(raw[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("%s: unterminated env var reference in %q", field, raw)
			}
			varName := raw[i+2 : i+2+end]
			if !envVarNameRe.MatchString(varName) {
				return "", fmt.Errorf("%s: invalid env var name %q", field, varName)
			}
			val, ok := os.LookupEnv(varName)
			if !ok || val == "" {
				return "", fmt.Errorf("%s: environment variable %q is unset or empty", field, varName)
			}
			b.WriteString(val)
			i += 2 + end + 1
			continue
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String(), nil
}

func parsePositiveDuration(raw, fallback, field string) (time.Duration, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		val = fallback
	}
	dur, err := time.ParseDuration(val)
	if err != nil {
		return 0, fmt.Errorf("%s %q: %w", field, val, err)
	}
	if dur <= 0 {
		return 0, fmt.Errorf("%s %q must be positive", field, val)
	}
	return dur, nil
}

// expandHomePath 跨平台展开用户主目录前缀（$HOME、${HOME}、~、%USERPROFILE%），
// 使用 os.UserHomeDir 与 OS 原生 filepath.Join 拼接，同时拒绝意外展开其他未声明环境变量。
func expandHomePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	rel, matched := stripHomePrefix(trimmed)
	if !matched {
		return filepath.Clean(trimmed), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("cannot resolve HOME: %w", err)
	}
	if rel == "" {
		return filepath.Clean(home), nil
	}
	// 同时按 '/' 与 '\' 切分相对片段，使 Windows 风格 %USERPROFILE%\a\b 与 POSIX 风格 ~/a/b 跨平台一致展开。
	parts := strings.FieldsFunc(rel, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	elems := make([]string, 0, len(parts)+1)
	elems = append(elems, home)
	elems = append(elems, parts...)
	return filepath.Clean(filepath.Join(elems...)), nil
}

// stripHomePrefix 识别受支持的主目录前缀并剥离其后的相对路径，不匹配时返回 matched=false。
func stripHomePrefix(s string) (rel string, matched bool) {
	for _, tok := range []string{"$HOME", "${HOME}", "~"} {
		if s == tok {
			return "", true
		}
		if strings.HasPrefix(s, tok) && len(s) > len(tok) {
			sep := s[len(tok)]
			if sep == '/' || sep == '\\' {
				return s[len(tok)+1:], true
			}
		}
	}
	const winTok = "%USERPROFILE%"
	if len(s) >= len(winTok) && strings.EqualFold(s[:len(winTok)], winTok) {
		if len(s) == len(winTok) {
			return "", true
		}
		sep := s[len(winTok)]
		if sep == '/' || sep == '\\' {
			return s[len(winTok)+1:], true
		}
	}
	return "", false
}
