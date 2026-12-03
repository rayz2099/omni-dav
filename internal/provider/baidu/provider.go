package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
	"omni-dav/internal/store"
)

var _ provider.StorageProvider = (*Provider)(nil)

// Option 用于注入测试用 HTTP 客户端、自定义网关地址、重试参数与日志器。
type Option func(*Provider)

// WithHTTPClient 覆盖底层 HTTP 客户端，便于单元测试接入 httptest.Server 或自定义传输层。
func WithHTTPClient(hc *http.Client) Option {
	return func(p *Provider) {
		p.client.setHTTPClient(hc)
	}
}

// WithLogger 注入结构化日志记录器，并自动绑定当前租户字段便于多账号日志检索。
func WithLogger(log *slog.Logger) Option {
	return func(p *Provider) {
		if log != nil {
			p.client.log = log.With(slog.String("tenant", p.tenant))
		}
	}
}

// WithAPIBase 覆盖 pan.baidu.com 接口基址（主要用于测试桩地址重定向）。
func WithAPIBase(base string) Option {
	return func(p *Provider) {
		if cleaned := trimBaseURL(base); cleaned != "" {
			p.client.apiBase = cleaned
		}
	}
}

// WithOAuthBase 覆盖 openapi.baidu.com 鉴权接口基址。
func WithOAuthBase(base string) Option {
	return func(p *Provider) {
		if cleaned := trimBaseURL(base); cleaned != "" {
			p.client.oauthBase = cleaned
		}
	}
}

// WithUploadBase 覆盖 locateupload 失败后的备用上传网关地址。
func WithUploadBase(base string) Option {
	return func(p *Provider) {
		if cleaned := trimBaseURL(base); cleaned != "" {
			p.client.uploadBase = cleaned
		}
	}
}

// WithClock 注入可控时钟，用于确定性测试本地时间戳与过期时间计算。
func WithClock(now func() time.Time) Option {
	return func(p *Provider) {
		if now != nil {
			p.client.now = now
		}
	}
}

// WithRetryConfig 配置频控指数退避的最大重试次数与退避窗口。
func WithRetryConfig(maxRateRetries int, baseBackoff, maxBackoff time.Duration) Option {
	return func(p *Provider) {
		if maxRateRetries >= 0 {
			p.client.maxRateRetries = maxRateRetries
		}
		if baseBackoff > 0 {
			p.client.baseBackoff = baseBackoff
		}
		if maxBackoff > 0 {
			p.client.maxBackoff = maxBackoff
		}
	}
}

func withPartSizeBytes(sz int64) Option {
	return func(p *Provider) {
		if sz > 0 {
			p.partSize = sz
		}
	}
}

func withDevicePollInterval(d time.Duration) Option {
	return func(p *Provider) {
		if d > 0 {
			p.devicePollInterval = d
		}
	}
}

// TokenKey 生成租户隔离的 TokenStore 键名（格式 "baidu:<tenant>"），
// 强制不同租户使用独立凭证槽位，杜绝与旧单租户键 "baidu" 混用或静默回退。
func TokenKey(tenant string) string {
	return ProviderName + ":" + tenant
}

// Provider 实现基于百度网盘官方 OpenAPI 的 provider.StorageProvider 接口。
// 构造阶段不主动发起网络请求，以便 omni-dav auth 命令在尚未持有凭证时也能复用同一驱动实例完成授权。
type Provider struct {
	tenant             string
	tokenKey           string
	client             *apiClient
	remoteRoot         string
	partMu             sync.Mutex
	partSize           int64
	devicePollInterval time.Duration
}

// NewProvider 校验租户名、百度配置与 TokenStore 并初始化多租户驱动实例。
func NewProvider(tenant string, cfg config.BaiduConfig, tokenStore *store.TokenStore, opts ...Option) (*Provider, error) {
	if err := config.ValidateTenantName(tenant); err != nil {
		return nil, fmt.Errorf("baidu: %w", err)
	}
	if tokenStore == nil {
		return nil, errors.New("baidu: token store is required")
	}

	normCfg, err := normalizeBaiduConfig(cfg)
	if err != nil {
		return nil, err
	}

	tokenKey := TokenKey(tenant)
	p := &Provider{
		tenant:     tenant,
		tokenKey:   tokenKey,
		client:     newAPIClient(tenant, tokenKey, normCfg, tokenStore),
		remoteRoot: normCfg.RemoteRoot,
	}
	if normCfg.PartSizeMB > 0 {
		p.partSize = int64(normCfg.PartSizeMB) * 1024 * 1024
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p, nil
}

func normalizeBaiduConfig(cfg config.BaiduConfig) (config.BaiduConfig, error) {
	if strings.TrimSpace(cfg.RemoteRoot) == "" {
		cfg.RemoteRoot = config.DefaultRemoteRoot
	}
	if !strings.HasPrefix(cfg.RemoteRoot, "/") {
		return cfg, fmt.Errorf("baidu: remoteRoot %q must start with '/'", cfg.RemoteRoot)
	}
	cfg.RemoteRoot = cleanRelPath(cfg.RemoteRoot)

	if cfg.EffectiveUseOnlineAPI() {
		if strings.TrimSpace(cfg.OnlineAPIURL) == "" {
			cfg.OnlineAPIURL = config.DefaultOnlineAPIURL
		}
	} else if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		return cfg, errors.New("baidu: clientID and clientSecret are required when useOnlineAPI is false")
	}

	if cfg.PartSizeMB < 0 {
		return cfg, fmt.Errorf("baidu: partSizeMB %d must be >= 0", cfg.PartSizeMB)
	}
	if cfg.UploadThread <= 0 {
		cfg.UploadThread = config.DefaultUploadThread
	}
	if cfg.TPSLimit <= 0 {
		cfg.TPSLimit = config.DefaultTPSLimit
	}
	if strings.TrimSpace(cfg.DownloadUA) == "" {
		cfg.DownloadUA = config.DefaultDownloadUA
	}
	return cfg, nil
}

// Name 返回当前租户驱动的唯一标识（"baidu:<tenant>"）。
func (p *Provider) Name() string {
	return p.tokenKey
}

// Tenant 返回当前驱动实例归属的租户名称。
func (p *Provider) Tenant() string {
	return p.tenant
}

// List 分页拉取指定目录下的全部直接子项，并将返回路径统一剥离 RemoteRoot 前缀。
func (p *Provider) List(ctx context.Context, dirPath string) ([]provider.Entry, error) {
	if ctx == nil {
		return nil, errors.New("baidu: context is required")
	}
	cleanDir := cleanRelPath(dirPath)
	items, err := p.listRaw(ctx, cleanDir)
	if err != nil {
		if cleanDir == "/" && errors.Is(err, provider.ErrNotFound) {
			// 云端 remoteRoot 在首次写入前可能尚未创建，将其视为空目录返回以与 Stat("/") 行为保持一致。
			return []provider.Entry{}, nil
		}
		return nil, err
	}
	entries := make([]provider.Entry, 0, len(items))
	for _, item := range items {
		entry := p.fileItemToEntry(item)
		if item.Path == "" && entry.Name != "" {
			entry.Path = path.Join(cleanDir, entry.Name)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (p *Provider) listRaw(ctx context.Context, cleanDir string) ([]FileItem, error) {
	remoteDir := p.toBaiduPath(cleanDir)
	var all []FileItem
	start := 0

	for {
		q := url.Values{}
		q.Set("method", "list")
		q.Set("dir", remoteDir)
		q.Set("order", "name")
		q.Set("desc", "0")
		q.Set("start", strconv.Itoa(start))
		q.Set("limit", strconv.Itoa(DefaultListLimit))
		q.Set("web", "web")
		q.Set("folder", "0")

		var resp ListResp
		if err := p.client.doAPI(ctx, http.MethodGet, "/rest/2.0/xpan/file", q, nil, &resp); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.IsNotFound() {
				return nil, fmt.Errorf("%w: %w", provider.ErrNotFound, err)
			}
			return nil, err
		}

		all = append(all, resp.List...)
		if len(resp.List) < DefaultListLimit {
			break
		}
		start += len(resp.List)
	}
	return all, nil
}

// Stat 获取单个文件或目录元信息；根目录直接返回目录 Entry，子路径通过查询父目录列表精确匹配。
func (p *Provider) Stat(ctx context.Context, relPath string) (*provider.Entry, error) {
	entry, _, err := p.statWithFsID(ctx, relPath)
	return entry, err
}

func (p *Provider) statWithFsID(ctx context.Context, relPath string) (*provider.Entry, uint64, error) {
	if ctx == nil {
		return nil, 0, errors.New("baidu: context is required")
	}
	cleanRel := cleanRelPath(relPath)
	if cleanRel == "/" {
		return &provider.Entry{
			Name:  "/",
			Path:  "/",
			IsDir: true,
		}, 0, nil
	}

	parent := path.Dir(cleanRel)
	targetName := path.Base(cleanRel)

	items, err := p.listRaw(ctx, parent)
	if err != nil {
		return nil, 0, err
	}
	for _, item := range items {
		entry := p.fileItemToEntry(item)
		if entry.Path == cleanRel || entry.Name == targetName {
			return &entry, item.FsID, nil
		}
	}
	return nil, 0, fmt.Errorf("%w: %s", provider.ErrNotFound, cleanRel)
}

// Open 流式打开远端文件：先 Stat 取得 fs_id，再通过 filemetas 获取 dlink 并透传 Range 请求读取。
func (p *Provider) Open(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, *provider.Entry, error) {
	if ctx == nil {
		return nil, nil, errors.New("baidu: context is required")
	}
	if offset < 0 {
		return nil, nil, fmt.Errorf("baidu: invalid negative offset %d", offset)
	}

	entry, fsID, err := p.statWithFsID(ctx, relPath)
	if err != nil {
		return nil, nil, err
	}
	if entry.IsDir {
		return nil, nil, fmt.Errorf("baidu: cannot open directory %q", entry.Path)
	}
	if fsID == 0 {
		return nil, nil, fmt.Errorf("baidu: missing fs_id for %q", entry.Path)
	}
	if offset > entry.Size {
		return nil, nil, fmt.Errorf("baidu: offset %d exceeds file size %d", offset, entry.Size)
	}
	if entry.Size > 0 && offset == entry.Size {
		return io.NopCloser(strings.NewReader("")), entry, nil
	}

	refreshed := false
	rateAttempt := 0
	for {
		meta, err := p.fetchFileMeta(ctx, fsID)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(meta.DLink) == "" {
			return nil, nil, fmt.Errorf("baidu: filemetas returned empty dlink for %q", entry.Path)
		}

		tok, err := p.client.getAccessToken(ctx, false)
		if err != nil {
			return nil, nil, err
		}

		rc, dlErr := p.client.openDownloadStream(ctx, meta.DLink, tok, offset, length, entry.Size)
		if dlErr == nil {
			return rc, entry, nil
		}

		if isAuthHTTPFailure(dlErr) {
			latestTok, checkErr := p.client.getAccessToken(ctx, false)
			if checkErr == nil && latestTok != "" && latestTok != tok {
				continue
			}
			if !refreshed {
				p.client.log.Warn("baidu dlink rejected access token, forcing refresh", "path", entry.Path, "error", dlErr)
				if _, refErr := p.client.getAccessToken(ctx, true); refErr != nil {
					return nil, nil, fmt.Errorf("baidu refresh token on download failure: %w", refErr)
				}
				refreshed = true
				continue
			}
		}

		if isTransientRateFailure(dlErr) && rateAttempt < p.client.maxRateRetries {
			delay := p.client.computeBackoff(rateAttempt)
			rateAttempt++
			p.client.log.Warn("baidu dlink hit rate limit, backing off",
				"path", entry.Path, "attempt", rateAttempt, "delay", delay, "error", dlErr)
			if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
				return nil, nil, sleepErr
			}
			continue
		}

		p.client.log.Error("baidu dlink download failed", "path", entry.Path, "error", dlErr)
		return nil, nil, dlErr
	}
}

func (p *Provider) fetchFileMeta(ctx context.Context, fsID uint64) (*FileMetaItem, error) {
	q := url.Values{}
	q.Set("method", "filemetas")
	q.Set("fsids", fmt.Sprintf("[%d]", fsID))
	q.Set("dlink", "1")

	var resp FileMetasResp
	if err := p.client.doAPI(ctx, http.MethodGet, "/rest/2.0/xpan/multimedia", q, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.List) == 0 {
		return nil, fmt.Errorf("%w: fs_id %d missing in filemetas", provider.ErrNotFound, fsID)
	}
	return &resp.List[0], nil
}

// Mkdir 按父到子顺序逐级创建远端目录；若目录已存在则校验类型后幂等返回 nil，若同名对象为文件则返回 ErrAlreadyExists。
func (p *Provider) Mkdir(ctx context.Context, relPath string) error {
	if ctx == nil {
		return errors.New("baidu: context is required")
	}
	cleanRel := cleanRelPath(relPath)
	if cleanRel == "/" {
		return nil
	}

	parts := strings.Split(strings.TrimPrefix(cleanRel, "/"), "/")
	cur := ""
	for _, seg := range parts {
		cur += "/" + seg
		if err := p.createDirSingle(ctx, cur); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) createDirSingle(ctx context.Context, cleanRel string) error {
	remoteDir := p.toBaiduPath(cleanRel)
	ts := strconv.FormatInt(p.client.now().Unix(), 10)

	q := url.Values{}
	q.Set("method", "create")

	form := url.Values{}
	form.Set("path", remoteDir)
	form.Set("isdir", "1")
	form.Set("rtype", "0")
	form.Set("local_ctime", ts)
	form.Set("local_mtime", ts)

	var resp CreateResp
	err := p.client.doAPI(ctx, http.MethodPost, "/rest/2.0/xpan/file", q, form, &resp)
	if err == nil {
		return nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.IsAlreadyExists() {
		entry, statErr := p.Stat(ctx, cleanRel)
		if statErr != nil {
			return statErr
		}
		if !entry.IsDir {
			return fmt.Errorf("%w: %s is a file", provider.ErrAlreadyExists, cleanRel)
		}
		return nil
	}
	return err
}

// Remove 删除指定远端文件或目录（不允许删除 RemoteRoot 自身）。
func (p *Provider) Remove(ctx context.Context, relPath string) error {
	if ctx == nil {
		return errors.New("baidu: context is required")
	}
	cleanRel := cleanRelPath(relPath)
	if cleanRel == "/" {
		return errors.New("baidu: cannot remove remote root")
	}

	remotePath := p.toBaiduPath(cleanRel)
	payload, err := json.Marshal([]string{remotePath})
	if err != nil {
		return fmt.Errorf("baidu: marshal delete filelist: %w", err)
	}
	return p.execFileManager(ctx, "delete", string(payload), false)
}

// Move 移动或重命名远端文件/目录；同一父目录下使用 rename，跨目录使用 move 并覆盖同名目标。
func (p *Provider) Move(ctx context.Context, src, dst string) error {
	return p.moveOrCopy(ctx, src, dst, false)
}

// Copy 在百度网盘服务端同后端复制文件或目录，避免下行再上行的双倍带宽消耗。
func (p *Provider) Copy(ctx context.Context, src, dst string) error {
	return p.moveOrCopy(ctx, src, dst, true)
}

func (p *Provider) moveOrCopy(ctx context.Context, src, dst string, isCopy bool) error {
	if ctx == nil {
		return errors.New("baidu: context is required")
	}
	cleanSrc := cleanRelPath(src)
	cleanDst := cleanRelPath(dst)
	if cleanSrc == "/" || cleanDst == "/" {
		return errors.New("baidu: cannot move or copy remote root")
	}
	if cleanSrc == cleanDst {
		_, err := p.Stat(ctx, cleanSrc)
		return err
	}

	remoteSrc := p.toBaiduPath(cleanSrc)
	remoteDst := p.toBaiduPath(cleanDst)
	srcDir := path.Dir(remoteSrc)
	dstDir := path.Dir(remoteDst)
	dstName := path.Base(remoteDst)

	opera := "move"
	item := FileManagerItem{
		Path:    remoteSrc,
		Dest:    dstDir,
		NewName: dstName,
		OnDup:   "overwrite",
	}
	if isCopy {
		opera = "copy"
	} else if srcDir == dstDir {
		opera = "rename"
		item.Dest = ""
	}

	payload, err := json.Marshal([]FileManagerItem{item})
	if err != nil {
		return fmt.Errorf("baidu: marshal %s filelist: %w", opera, err)
	}
	return p.execFileManager(ctx, opera, string(payload), true)
}

func (p *Provider) execFileManager(ctx context.Context, opera, filelistJSON string, withOndup bool) error {
	q := url.Values{}
	q.Set("method", "filemanager")
	q.Set("opera", opera)

	form := url.Values{}
	form.Set("async", "0")
	form.Set("filelist", filelistJSON)
	if withOndup {
		form.Set("ondup", "overwrite")
	}

	var resp FileManagerResp
	if err := p.client.doAPI(ctx, http.MethodPost, "/rest/2.0/xpan/file", q, form, &resp); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.IsNotFound() {
			return fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
		return err
	}

	for _, item := range resp.Info {
		if item.Errno != 0 {
			apiErr := &APIError{
				Endpoint:  "/rest/2.0/xpan/file?method=filemanager&opera=" + opera,
				HTTPCode:  http.StatusOK,
				Errno:     item.Errno,
				ErrMsg:    fmt.Sprintf("filemanager item failed for %s", item.Path),
				RequestID: requestIDString(resp.RequestID),
			}
			p.client.log.Error("baidu filemanager item failed", "opera", opera, "path", item.Path, "errno", item.Errno)
			if apiErr.IsNotFound() {
				return fmt.Errorf("%w: %w", provider.ErrNotFound, apiErr)
			}
			return apiErr
		}
	}
	return nil
}

func (p *Provider) toBaiduPath(relPath string) string {
	cleanRel := cleanRelPath(relPath)
	if p.remoteRoot == "/" {
		return cleanRel
	}
	if cleanRel == "/" {
		return p.remoteRoot
	}
	return path.Join(p.remoteRoot, cleanRel)
}

func (p *Provider) fromBaiduPath(baiduPath string) string {
	bp := cleanRelPath(baiduPath)
	if p.remoteRoot == "/" {
		return bp
	}
	if bp == p.remoteRoot {
		return "/"
	}
	prefix := p.remoteRoot + "/"
	if strings.HasPrefix(bp, prefix) {
		return "/" + strings.TrimPrefix(bp, prefix)
	}
	return bp
}

func (p *Provider) fileItemToEntry(item FileItem) provider.Entry {
	rel := p.fromBaiduPath(item.Path)
	name := item.ServerFilename
	if name == "" {
		name = path.Base(rel)
	}
	return provider.Entry{
		Name:       name,
		Path:       rel,
		Size:       item.Size,
		IsDir:      item.IsDir == 1,
		ModTime:    unixOrZero(item.ServerMtime, item.LocalMtime),
		CreateTime: unixOrZero(item.ServerCtime, item.LocalCtime),
		ETag:       item.MD5,
	}
}

func unixOrZero(primary, fallback int64) time.Time {
	if primary > 0 {
		return time.Unix(primary, 0).UTC()
	}
	if fallback > 0 {
		return time.Unix(fallback, 0).UTC()
	}
	return time.Time{}
}

func cleanRelPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimLeft(trimmed, "/"))
}
