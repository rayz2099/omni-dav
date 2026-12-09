package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"omni-dav/internal/cryptox"
)

const (
	// DefaultOnlineAPIURL 为 OpenList 官方托管的百度网盘在线刷新接口。
	DefaultOnlineAPIURL = "https://api.oplist.org/baiduyun/renewapi"
	// DefaultRemoteRoot 为百度网盘默认挂载根目录，使用统一顶层 /dav 目录便于直接查看与管理同步数据。
	DefaultRemoteRoot = "/dav"
	// DefaultListen 为默认 HTTP WebDAV 服务监听地址。
	// why: 网关唯一消费方是本机 rclone 挂载与健康检查，默认绑定回环 127.0.0.2 防止新节点忘配时暴露 /dav；
	// 选 127.0.0.2 而非 127.0.0.1 是为了与本机其他常用回环服务在地址层面天然隔离。
	DefaultListen = "127.0.0.2:18080"
	// DefaultDavPrefix 为默认 WebDAV 路由前缀。
	DefaultDavPrefix = "/dav"
	// DefaultTokenStorePath 为默认 OAuth2 凭证持久化路径。
	DefaultTokenStorePath = "$HOME/.local/share/omni-dav/tokens.json"
	// DefaultStatePath 为默认本地同步状态索引路径。
	DefaultStatePath = "$HOME/.local/share/omni-dav/state.json"
	// DefaultDownloadUA 为百度网盘直链下载必须携带的 User-Agent。
	DefaultDownloadUA = "pan.baidu.com"
	// DefaultDirInterval 为默认目录巡检周期。
	DefaultDirInterval = "5m"
	// DefaultDirDebounce 为默认文件变更防抖延迟。
	DefaultDirDebounce = "3s"
	// DefaultUploadThread 为分片并发上传默认协程数。
	DefaultUploadThread = 3
	// DefaultTPSLimit 为默认每秒 API 请求限流阈值。
	DefaultTPSLimit = 3
	// DefaultBaiduClientID 与 DefaultBaiduClientSecret 来自 OpenList 公开桌面端 OAuth 应用，
	// 允许无参数直接走百度 Device Code 授权与官方续期，免去个人用户申请开发者应用。
	DefaultBaiduClientID     = "NqOMXF6XGhGRIGemsQ9nG0Na"
	DefaultBaiduClientSecret = "SVT6xpMdLcx6v4aCR4wT8BBOTbzFO8LM"
	// DefaultReadCacheDir 为 WebDAV 本地磁盘读缓存默认目录，用于持久化保存照片与小文件以加速 Finder 重复读取。
	DefaultReadCacheDir = "$HOME/.cache/omni-dav/read-cache"
	// DefaultReadCacheMaxFileSizeMB 限制单文件允许进入磁盘读缓存的默认上限，避免大视频挤爆磁盘缓存。
	DefaultReadCacheMaxFileSizeMB = 64
	// DefaultDirCacheTTL 为 WebDAV 目录列表与元信息缓存默认过期时间。
	DefaultDirCacheTTL = "20s"
)

// tenantNameRe 约束租户名称仅允许 ASCII 字母/数字开头，后续可含字母、数字、点、下划线或连字符，
// 防止路径分隔符、冒号或空白字符破坏 WebDAV 虚拟目录路由与 TokenStore 键格式（baidu:<tenant>）。
var tenantNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ValidateTenantName 校验租户名称合法性，拒绝空值、非法字符及路径穿越片段 ".."。
func ValidateTenantName(name string) error {
	if name == "" {
		return errors.New("tenant name must not be empty")
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("tenant name %q must not contain '..'", name)
	}
	if !tenantNameRe.MatchString(name) {
		return fmt.Errorf("tenant name %q must match ^[a-zA-Z0-9][a-zA-Z0-9._-]*$", name)
	}
	return nil
}

// bootstrapConfigJSONC 生成包含指定租户的最小合法多租户 JSONC 配置，供首次 auth 自动初始化。
func bootstrapConfigJSONC(tenant string) string {
	return fmt.Sprintf(`{
  // omni-dav 最小默认配置（由 omni-dav auth 自动初始化）
  // 完整字段说明请参考 config.example.json
  "tenants": {
    %q: {
      "baidu": {
        "remoteRoot": "/dav",
        "useOnlineAPI": false,
      },
    },
  },
  "dirs": [],
}
`, tenant)
}

// Config 定义 omni-dav 单文件 JSONC 全局配置结构（纯多租户模型，不兼容旧顶层 baidu 字段）。
type Config struct {
	Server         ServerConfig            `json:"server"`
	Cache          CacheConfig             `json:"cache"`
	TokenStorePath string                  `json:"tokenStorePath"`
	StatePath      string                  `json:"statePath"`
	Tenants        map[string]TenantConfig `json:"tenants"`
	Encryption     EncryptionConfig        `json:"encryption"`
	Dirs           []DirConfig             `json:"dirs"`
}

// CacheConfig 控制 WebDAV 读链路缓存（目录元信息 TTL 与本地磁盘文件缓存），用于加速 Finder 看图与缩略图读取。
type CacheConfig struct {
	Dir           string `json:"dir"`
	MaxSizeMB     int    `json:"maxSizeMB"`
	MaxFileSizeMB int    `json:"maxFileSizeMB"`
	DirCacheTTL   string `json:"dirCacheTTL"`
}

// TenantConfig 描述单个租户账号对应的存储后端配置，为后续多账号与多后端扩展提供隔离边界。
type TenantConfig struct {
	Baidu BaiduConfig `json:"baidu"`
}

// ServerConfig 控制 WebDAV HTTP 网关监听、主机标识与 BasicAuth 鉴权。
type ServerConfig struct {
	Listen          string `json:"listen"`
	DavPrefix       string `json:"davPrefix"`
	Hostname        string `json:"hostname"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	ReadOnly        bool   `json:"readOnly"`
	IgnoreAppleJunk *bool  `json:"ignoreAppleJunk"`
}

// BaiduConfig 定义百度网盘 OpenAPI 刷新策略、限流参数与上传分片配置。
type BaiduConfig struct {
	RemoteRoot   string `json:"remoteRoot"`
	UseOnlineAPI *bool  `json:"useOnlineAPI"`
	OnlineAPIURL string `json:"onlineAPIURL"`
	ClientID     string `json:"clientID"`
	ClientSecret string `json:"clientSecret"`
	PartSizeMB   int    `json:"partSizeMB"`
	UploadThread int    `json:"uploadThread"`
	TPSLimit     int    `json:"tpsLimit"`
	DownloadUA   string `json:"downloadUA"`
	// UploadAPI 允许显式覆盖上传网关域名；为空时按 locateupload 协商或官方默认域名上传。
	UploadAPI string `json:"uploadAPI"`
}

// EncryptionConfig 定义端到端对称加密密钥（base64 编码的 32 字节 AES-256 key）。
// why: 密钥与配置同仓 git 托管换取运维简单性；缺失时由启动期自动生成并写回，不做静默降级。
type EncryptionConfig struct {
	Key string `json:"key"`
}

// DirConfig 描述单个本地同步目录及其归属租户、映射远端路径、插件链路与监听参数。
type DirConfig struct {
	Tenant     string   `json:"tenant"`
	Name       string   `json:"name"`
	LocalPath  string   `json:"localPath"`
	RemotePath string   `json:"remotePath"`
	Plugins    []string `json:"plugins"`
	Excludes   []string `json:"excludes"`
	SkipHidden *bool    `json:"skipHidden"`
	Watch      *bool    `json:"watch"`
	Interval   string   `json:"interval"`
	Debounce   string   `json:"debounce"`
}

// DefaultPath 返回默认 JSONC 配置文件路径（~/.config/omni-dav/config.json）。
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "omni-dav", "config.json")
}

// Load 读取并校验指定路径的 JSONC 配置文件；path 为空时使用 DefaultPath。
// 若文件不存在、JSONC 语法非法或必填字段缺失，必须显式返回错误而非静默回退默认配置。
func Load(cfgPath string) (*Config, error) {
	target := cfgPath
	if target == "" {
		target = DefaultPath()
		if target == "" {
			return nil, errors.New("config: cannot determine default config path because HOME is unavailable")
		}
	}

	expanded, err := expandHomePath(target)
	if err != nil {
		return nil, fmt.Errorf("config: expand path %q: %w", target, err)
	}

	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", expanded, err)
	}

	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config: load %s: %w", expanded, err)
	}
	return cfg, nil
}

// LoadOrBootstrap 加载配置文件；仅当 cfgPath 为空且默认路径文件不存在时，
// 校验租户名称合法性后自动创建父目录（0700）并写入最小合法多租户 JSONC 配置（0600）再加载返回。
// 若调用方显式指定了自定义 cfgPath 且文件不存在，严禁自动创建，直接返回错误。
func LoadOrBootstrap(cfgPath string, tenant string) (*Config, error) {
	if cfgPath != "" {
		return Load(cfgPath)
	}

	defPath := DefaultPath()
	if defPath == "" {
		return nil, errors.New("config: cannot determine default config path because HOME is unavailable")
	}

	_, statErr := os.Stat(defPath)
	if statErr == nil {
		return Load(defPath)
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("config: stat %s: %w", defPath, statErr)
	}

	if err := ValidateTenantName(tenant); err != nil {
		return nil, fmt.Errorf("config: bootstrap requires valid tenant name: %w", err)
	}

	dir := filepath.Dir(defPath)
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		return nil, fmt.Errorf("config: create dir %s: %w", dir, mkErr)
	}

	f, openErr := os.OpenFile(defPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if openErr != nil {
		if errors.Is(openErr, os.ErrExist) {
			return Load(defPath)
		}
		return nil, fmt.Errorf("config: bootstrap %s: %w", defPath, openErr)
	}

	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		_ = f.Close()
		_ = os.Remove(defPath)
		return nil, fmt.Errorf("config: chmod bootstrap %s: %w", defPath, chmodErr)
	}
	body := bootstrapConfigJSONC(tenant)
	_, writeErr := f.WriteString(body)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(defPath)
		return nil, fmt.Errorf("config: write bootstrap %s: %w", defPath, writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(defPath)
		return nil, fmt.Errorf("config: close bootstrap %s: %w", defPath, closeErr)
	}

	return Load(defPath)
}

// Parse 解析 JSONC 字节流，展开 $HOME 路径、填充默认值并执行严格校验。
func Parse(data []byte) (*Config, error) {
	cleaned, err := stripJSONC(data)
	if err != nil {
		return nil, fmt.Errorf("strip jsonc: %w", err)
	}

	var cfg Config
	rd := bytes.NewReader(cleaned)
	dec := json.NewDecoder(rd)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode json: %w", err)
	}
	// 防止根对象之后夹带多余垃圾数据被忽略。
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("decode json: unexpected trailing content after root object")
	}

	if err := cfg.applyDefaultsAndExpand(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// TenantNames 返回按字典序排列的全部已配置租户名称，确保初始化、校验与 WebDAV 根列举顺序确定。
func (c *Config) TenantNames() []string {
	if c == nil || len(c.Tenants) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Tenants))
	for name := range c.Tenants {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DirsForTenant 返回归属于指定租户的全部目录配置，保持原始配置声明顺序。
func (c *Config) DirsForTenant(tenant string) []DirConfig {
	if c == nil || len(c.Dirs) == 0 {
		return nil
	}
	var out []DirConfig
	for _, d := range c.Dirs {
		if d.Tenant == tenant {
			out = append(out, d)
		}
	}
	return out
}

// EffectiveHostname 返回生效的主机名；若未配置则读取系统 os.Hostname。
func (c *Config) EffectiveHostname() string {
	if c != nil && strings.TrimSpace(c.Server.Hostname) != "" {
		return strings.TrimSpace(c.Server.Hostname)
	}
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(host)
}

// EffectiveUseOnlineAPI 返回是否启用 OpenList 在线刷新接口（缺省为 false，优先使用官方 OAuth2 流程）。
func (b BaiduConfig) EffectiveUseOnlineAPI() bool {
	if b.UseOnlineAPI == nil {
		return false
	}
	return *b.UseOnlineAPI
}

// EffectiveIgnoreAppleJunk 返回是否拦截 macOS Finder 元数据探测文件（缺省为 true，避免无谓消耗网盘 API 配额）。
func (s ServerConfig) EffectiveIgnoreAppleJunk() bool {
	if s.IgnoreAppleJunk == nil {
		return true
	}
	return *s.IgnoreAppleJunk
}

// EffectiveDirCacheTTL 返回目录列表短缓存过期时间；缺省为 20s，配置为 "0s" 时关闭目录缓存。
func (c CacheConfig) EffectiveDirCacheTTL() time.Duration {
	raw := strings.TrimSpace(c.DirCacheTTL)
	if raw == "" {
		raw = DefaultDirCacheTTL
	}
	dur, err := time.ParseDuration(raw)
	if err != nil || dur < 0 {
		return 20 * time.Second
	}
	return dur
}

// EffectiveSkipHidden 返回是否默认跳过点号开头的隐藏文件与目录（缺省为 true）。
func (d DirConfig) EffectiveSkipHidden() bool {
	if d.SkipHidden == nil {
		return true
	}
	return *d.SkipHidden
}

// EffectiveWatch 返回是否启用 fsnotify 实时文件监听（缺省为 true）。
func (d DirConfig) EffectiveWatch() bool {
	if d.Watch == nil {
		return true
	}
	return *d.Watch
}

// EffectiveName 返回目录配置名称；未设置时回退到本地目录 basename。
func (d DirConfig) EffectiveName() string {
	if trimmed := strings.TrimSpace(d.Name); trimmed != "" {
		return trimmed
	}
	if d.LocalPath == "" {
		return ""
	}
	cleanLocal := filepath.Clean(d.LocalPath)
	return filepath.Base(cleanLocal)
}

// IntervalDuration 解析目录全量增量巡检周期。
func (d DirConfig) IntervalDuration() (time.Duration, error) {
	raw := strings.TrimSpace(d.Interval)
	if raw == "" {
		raw = DefaultDirInterval
	}
	dur, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid interval %q: %w", raw, err)
	}
	if dur <= 0 {
		return 0, fmt.Errorf("interval %q must be positive", raw)
	}
	return dur, nil
}

// DebounceDuration 解析目录文件事件防抖延迟。
func (d DirConfig) DebounceDuration() (time.Duration, error) {
	raw := strings.TrimSpace(d.Debounce)
	if raw == "" {
		raw = DefaultDirDebounce
	}
	dur, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid debounce %q: %w", raw, err)
	}
	if dur < 0 {
		return 0, fmt.Errorf("debounce %q must be non-negative", raw)
	}
	return dur, nil
}

// HasPlugin 检查该目录是否启用了指定插件名称。
func (d DirConfig) HasPlugin(name string) bool {
	for _, p := range d.Plugins {
		if p == name {
			return true
		}
	}
	return false
}

// ResolveDirRemotePath 计算目录对应的标准化远端相对路径（相对于 Provider RemoteRoot）。
// 未显式指定 RemotePath 时，按 /{hostname}/{real-dir} 映射（例如 /home/linran/notes -> /lewis/home/linran/notes）。
func (c *Config) ResolveDirRemotePath(dir DirConfig) string {
	if strings.TrimSpace(dir.RemotePath) != "" {
		return cleanPOSIXPath(dir.RemotePath)
	}
	host := c.EffectiveHostname()
	cleanLocal := filepath.Clean(dir.LocalPath)
	slashPath := filepath.ToSlash(cleanLocal)
	relLocal := strings.TrimPrefix(slashPath, "/")
	if host == "" {
		return cleanPOSIXPath("/" + relLocal)
	}
	rawRemote := "/" + host + "/" + relLocal
	return cleanPOSIXPath(rawRemote)
}

func (c *Config) applyDefaultsAndExpand() error {
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = DefaultListen
	}
	if strings.TrimSpace(c.Server.DavPrefix) == "" {
		c.Server.DavPrefix = DefaultDavPrefix
	}
	if strings.TrimSpace(c.Server.Hostname) == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			return fmt.Errorf("resolve system hostname: %w", err)
		}
		c.Server.Hostname = strings.TrimSpace(host)
	}
	if c.Server.IgnoreAppleJunk == nil {
		c.Server.IgnoreAppleJunk = boolPtr(true)
	}

	if strings.TrimSpace(c.Cache.Dir) == "" {
		c.Cache.Dir = DefaultReadCacheDir
	}
	cacheDir, err := expandHomePath(c.Cache.Dir)
	if err != nil {
		return fmt.Errorf("expand cache.dir: %w", err)
	}
	c.Cache.Dir = cacheDir
	if c.Cache.MaxSizeMB > 0 && c.Cache.MaxFileSizeMB == 0 {
		c.Cache.MaxFileSizeMB = min(DefaultReadCacheMaxFileSizeMB, c.Cache.MaxSizeMB)
	}
	if strings.TrimSpace(c.Cache.DirCacheTTL) == "" {
		c.Cache.DirCacheTTL = DefaultDirCacheTTL
	}

	if strings.TrimSpace(c.TokenStorePath) == "" {
		c.TokenStorePath = DefaultTokenStorePath
	}
	tokenPath, err := expandHomePath(c.TokenStorePath)
	if err != nil {
		return fmt.Errorf("expand tokenStorePath: %w", err)
	}
	c.TokenStorePath = tokenPath

	if strings.TrimSpace(c.StatePath) == "" {
		c.StatePath = DefaultStatePath
	}
	statePath, err := expandHomePath(c.StatePath)
	if err != nil {
		return fmt.Errorf("expand statePath: %w", err)
	}
	c.StatePath = statePath

	for name, tc := range c.Tenants {
		applyBaiduDefaults(&tc.Baidu)
		c.Tenants[name] = tc
	}

	for i := range c.Dirs {
		d := &c.Dirs[i]
		if strings.TrimSpace(d.LocalPath) != "" {
			expanded, err := expandHomePath(d.LocalPath)
			if err != nil {
				return fmt.Errorf("dirs[%d].localPath: %w", i, err)
			}
			d.LocalPath = expanded
		}
		if d.SkipHidden == nil {
			d.SkipHidden = boolPtr(true)
		}
		if d.Watch == nil {
			d.Watch = boolPtr(true)
		}
		if strings.TrimSpace(d.Interval) == "" {
			d.Interval = DefaultDirInterval
		}
		if strings.TrimSpace(d.Debounce) == "" {
			d.Debounce = DefaultDirDebounce
		}
	}

	return nil
}

// Validate 对配置执行完整边界与一致性校验，禁止任何隐式降级。
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}

	if err := validateServer(&c.Server); err != nil {
		return err
	}
	if err := validateCache(&c.Cache); err != nil {
		return err
	}
	if !filepath.IsAbs(c.TokenStorePath) {
		return fmt.Errorf("tokenStorePath %q must be an absolute path", c.TokenStorePath)
	}
	if !filepath.IsAbs(c.StatePath) {
		return fmt.Errorf("statePath %q must be an absolute path", c.StatePath)
	}
	if err := c.validateTenants(); err != nil {
		return err
	}
	if err := validateEncryption(&c.Encryption); err != nil {
		return err
	}
	return c.validateDirs()
}

// applyBaiduDefaults 为单个租户的百度配置填充默认值；仅在 clientID 与 clientSecret 同时留空时注入公开桌面端凭证。
func applyBaiduDefaults(b *BaiduConfig) {
	if strings.TrimSpace(b.RemoteRoot) == "" {
		b.RemoteRoot = DefaultRemoteRoot
	}
	if b.UseOnlineAPI == nil {
		b.UseOnlineAPI = boolPtr(false)
	}
	if !b.EffectiveUseOnlineAPI() {
		idEmpty := strings.TrimSpace(b.ClientID) == ""
		secEmpty := strings.TrimSpace(b.ClientSecret) == ""
		// 仅当二者同时留空时注入内置公开桌面端应用凭证；只配其一则留给 Validate 显式报错。
		if idEmpty && secEmpty {
			b.ClientID = DefaultBaiduClientID
			b.ClientSecret = DefaultBaiduClientSecret
		}
	}
	if strings.TrimSpace(b.OnlineAPIURL) == "" {
		b.OnlineAPIURL = DefaultOnlineAPIURL
	}
	if b.UploadThread == 0 {
		b.UploadThread = DefaultUploadThread
	}
	if b.TPSLimit == 0 {
		b.TPSLimit = DefaultTPSLimit
	}
	if strings.TrimSpace(b.DownloadUA) == "" {
		b.DownloadUA = DefaultDownloadUA
	}
}

// validateTenants 按排序顺序校验所有租户名称与后端配置，确保错误信息可复现且不遗漏非法租户。
func (c *Config) validateTenants() error {
	if len(c.Tenants) == 0 {
		return errors.New("tenants must not be empty")
	}
	for _, name := range c.TenantNames() {
		if err := ValidateTenantName(name); err != nil {
			return fmt.Errorf("tenants[%q]: %w", name, err)
		}
		tc := c.Tenants[name]
		if err := validateBaidu(name, &tc.Baidu); err != nil {
			return err
		}
		c.Tenants[name] = tc
	}
	return nil
}

func validateServer(s *ServerConfig) error {
	if !strings.HasPrefix(s.DavPrefix, "/") {
		return fmt.Errorf("server.davPrefix %q must start with '/'", s.DavPrefix)
	}
	s.DavPrefix = cleanPOSIXPath(s.DavPrefix)

	if s.Username != "" && s.Password == "" {
		return errors.New("server.password is required when server.username is set")
	}
	if s.Password != "" && s.Username == "" {
		return errors.New("server.username is required when server.password is set")
	}
	if strings.TrimSpace(s.Hostname) == "" {
		return errors.New("server.hostname must not be empty")
	}
	return nil
}

func validateCache(c *CacheConfig) error {
	if c.MaxSizeMB < 0 {
		return fmt.Errorf("cache.maxSizeMB %d must be >= 0", c.MaxSizeMB)
	}
	if c.MaxFileSizeMB < 0 {
		return fmt.Errorf("cache.maxFileSizeMB %d must be >= 0", c.MaxFileSizeMB)
	}
	if c.MaxSizeMB > 0 {
		if !filepath.IsAbs(c.Dir) {
			return fmt.Errorf("cache.dir %q must be an absolute path", c.Dir)
		}
		if c.MaxFileSizeMB > c.MaxSizeMB {
			return fmt.Errorf("cache.maxFileSizeMB %d must not exceed cache.maxSizeMB %d", c.MaxFileSizeMB, c.MaxSizeMB)
		}
	}
	if raw := strings.TrimSpace(c.DirCacheTTL); raw != "" {
		dur, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("cache.dirCacheTTL %q: %w", raw, err)
		}
		if dur < 0 {
			return fmt.Errorf("cache.dirCacheTTL %q must be >= 0", raw)
		}
	}
	return nil
}

func validateBaidu(tenant string, b *BaiduConfig) error {
	prefix := fmt.Sprintf("tenants.%s.baidu", tenant)
	if !strings.HasPrefix(b.RemoteRoot, "/") {
		return fmt.Errorf("%s.remoteRoot %q must start with '/'", prefix, b.RemoteRoot)
	}
	b.RemoteRoot = cleanPOSIXPath(b.RemoteRoot)

	if b.EffectiveUseOnlineAPI() {
		if err := validateHTTPURL(b.OnlineAPIURL, prefix+".onlineAPIURL"); err != nil {
			return err
		}
	} else {
		if strings.TrimSpace(b.ClientID) == "" || strings.TrimSpace(b.ClientSecret) == "" {
			return fmt.Errorf("%s.clientID and %s.clientSecret are required when useOnlineAPI is false", prefix, prefix)
		}
	}

	if b.UploadAPI != "" {
		if err := validateHTTPURL(b.UploadAPI, prefix+".uploadAPI"); err != nil {
			return err
		}
	}
	if b.PartSizeMB < 0 {
		return fmt.Errorf("%s.partSizeMB %d must be >= 0", prefix, b.PartSizeMB)
	}
	if b.UploadThread <= 0 {
		return fmt.Errorf("%s.uploadThread %d must be > 0", prefix, b.UploadThread)
	}
	if b.TPSLimit <= 0 {
		return fmt.Errorf("%s.tpsLimit %d must be > 0", prefix, b.TPSLimit)
	}
	return nil
}

// validateEncryption 仅在密钥存在时校验格式；空密钥交由启动期自动生成补齐，构造插件时仍会显式失败。
func validateEncryption(e *EncryptionConfig) error {
	trimmed := strings.TrimSpace(e.Key)
	if trimmed == "" {
		return nil
	}
	if _, err := cryptox.ParseKey(trimmed); err != nil {
		return fmt.Errorf("encryption.key: %w", err)
	}
	e.Key = trimmed
	return nil
}

// tenantScopeKey 用于按租户隔离校验目录名称与远端路径唯一性，允许不同租户各自使用同名目录或远端路径。
type tenantScopeKey struct {
	tenant string
	value  string
}

func (c *Config) validateDirs() error {
	seenLocal := make(map[string]int, len(c.Dirs))
	seenRemote := make(map[tenantScopeKey]int, len(c.Dirs))
	seenName := make(map[tenantScopeKey]int, len(c.Dirs))

	for i := range c.Dirs {
		d := &c.Dirs[i]
		if strings.TrimSpace(d.Tenant) == "" {
			return fmt.Errorf("dirs[%d].tenant is required", i)
		}
		if _, ok := c.Tenants[d.Tenant]; !ok {
			return fmt.Errorf("dirs[%d].tenant %q is not defined in tenants", i, d.Tenant)
		}

		if strings.TrimSpace(d.LocalPath) == "" {
			return fmt.Errorf("dirs[%d].localPath is required", i)
		}
		if !filepath.IsAbs(d.LocalPath) {
			return fmt.Errorf("dirs[%d].localPath %q must be an absolute path or start with $HOME", i, d.LocalPath)
		}
		if prev, ok := seenLocal[d.LocalPath]; ok {
			return fmt.Errorf("dirs[%d].localPath %q duplicates dirs[%d]", i, d.LocalPath, prev)
		}
		seenLocal[d.LocalPath] = i

		dirName := d.EffectiveName()
		if dirName == "" {
			return fmt.Errorf("dirs[%d]: effective directory name must not be empty", i)
		}
		if strings.Contains(dirName, "/") {
			return fmt.Errorf("dirs[%d].name %q must not contain '/'", i, dirName)
		}
		nameKey := tenantScopeKey{tenant: d.Tenant, value: dirName}
		if prev, ok := seenName[nameKey]; ok {
			return fmt.Errorf("dirs[%d] effective name %q in tenant %q conflicts with dirs[%d]", i, dirName, d.Tenant, prev)
		}
		seenName[nameKey] = i

		if trimmedRemote := strings.TrimSpace(d.RemotePath); trimmedRemote != "" {
			if !strings.HasPrefix(trimmedRemote, "/") {
				return fmt.Errorf("dirs[%d].remotePath %q must start with '/'", i, d.RemotePath)
			}
			d.RemotePath = cleanPOSIXPath(trimmedRemote)
		}
		remote := c.ResolveDirRemotePath(*d)
		remoteKey := tenantScopeKey{tenant: d.Tenant, value: remote}
		if prev, ok := seenRemote[remoteKey]; ok {
			return fmt.Errorf("dirs[%d] remote path %q in tenant %q conflicts with dirs[%d]", i, remote, d.Tenant, prev)
		}
		seenRemote[remoteKey] = i

		if err := validateDirPlugins(i, d.Plugins); err != nil {
			return err
		}
		if _, err := d.IntervalDuration(); err != nil {
			return fmt.Errorf("dirs[%d]: %w", i, err)
		}
		if _, err := d.DebounceDuration(); err != nil {
			return fmt.Errorf("dirs[%d]: %w", i, err)
		}
	}
	return nil
}

// validateDirPlugins 校验插件名合法性与互斥关系；旧 GPG 名称显式报错并给出迁移提示，不做静默映射。
func validateDirPlugins(idx int, plugins []string) error {
	seen := make(map[string]struct{}, len(plugins))
	hasEnc := false
	hasArchiveEnc := false

	for _, p := range plugins {
		switch p {
		case "enc":
			hasEnc = true
		case "archive+enc":
			hasArchiveEnc = true
		case "gpg", "archive+gpg":
			return fmt.Errorf("dirs[%d].plugins %q was removed, use %q instead", idx, p, map[string]string{"gpg": "enc", "archive+gpg": "archive+enc"}[p])
		default:
			return fmt.Errorf("dirs[%d].plugins contains unsupported plugin %q", idx, p)
		}
		if _, dup := seen[p]; dup {
			return fmt.Errorf("dirs[%d].plugins contains duplicate plugin %q", idx, p)
		}
		seen[p] = struct{}{}
	}
	if hasEnc && hasArchiveEnc {
		return fmt.Errorf("dirs[%d].plugins cannot combine %q and %q", idx, "enc", "archive+enc")
	}
	return nil
}

func validateHTTPURL(raw, field string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s %q must be a valid http/https URL", field, raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q must use http or https scheme", field, raw)
	}
	return nil
}

// expandHomePath 仅展开前缀形式的 $HOME 与 ${HOME}，避免意外替换其他未声明的环境变量。
func expandHomePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	switch {
	case trimmed == "$HOME" || trimmed == "${HOME}":
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("cannot resolve HOME: %w", err)
		}
		return filepath.Clean(home), nil
	case strings.HasPrefix(trimmed, "$HOME/"):
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("cannot resolve HOME: %w", err)
		}
		rel := trimmed[len("$HOME/"):]
		joined := filepath.Join(home, rel)
		return filepath.Clean(joined), nil
	case strings.HasPrefix(trimmed, "${HOME}/"):
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("cannot resolve HOME: %w", err)
		}
		rel := trimmed[len("${HOME}/"):]
		joined := filepath.Join(home, rel)
		return filepath.Clean(joined), nil
	default:
		return filepath.Clean(trimmed), nil
	}
}

func cleanPOSIXPath(p string) string {
	trimmed := strings.TrimSpace(p)
	noLead := strings.TrimLeft(trimmed, "/")
	cleaned := path.Clean("/" + noLead)
	return cleaned
}

func boolPtr(v bool) *bool {
	return &v
}

// stripJSONC 移除 // 单行注释、/* */ 块注释以及对象/数组末尾的尾逗号，同时保留字符串字面量与换行符。
func stripJSONC(src []byte) ([]byte, error) {
	noComments, err := stripJSONComments(src)
	if err != nil {
		return nil, err
	}
	return stripTrailingCommas(noComments), nil
}

func stripJSONComments(src []byte) ([]byte, error) {
	out := make([]byte, 0, len(src))
	inStr := false
	escaped := false

	for i := 0; i < len(src); i++ {
		b := src[i]
		if inStr {
			out = append(out, b)
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inStr = false
			}
			continue
		}

		if b == '"' {
			inStr = true
			out = append(out, b)
			continue
		}

		if b == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) && src[i] == '\n' {
					out = append(out, '\n')
				}
				continue
			}
			if next == '*' {
				i += 2
				closed := false
				for i < len(src) {
					if src[i] == '\n' {
						out = append(out, '\n')
					}
					if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					return nil, errors.New("unterminated block comment")
				}
				continue
			}
		}

		out = append(out, b)
	}
	return out, nil
}

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inStr := false
	escaped := false

	for i := 0; i < len(src); i++ {
		b := src[i]
		if inStr {
			out = append(out, b)
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inStr = false
			}
			continue
		}

		if b == '"' {
			inStr = true
			out = append(out, b)
			continue
		}

		if b == ',' {
			j := i + 1
			for j < len(src) && isJSONSpace(src[j]) {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				// 跳过合法的 JSONC 尾逗号，使标准 encoding/json 可正常解析。
				continue
			}
		}

		out = append(out, b)
	}
	return out
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}
