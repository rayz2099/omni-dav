package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/store"
)

const (
	// maxJSONRespBytes 限制控制面 JSON 响应读取上限，防止异常响应体触发无界内存分配。
	maxJSONRespBytes int64 = 16 * 1024 * 1024
	// defaultMaxRateRetries 定义遇到 31034/31066 等频控错误时的最大重试次数。
	defaultMaxRateRetries = 4
	// defaultBaseBackoff 定义频控指数退避初始等待时长。
	defaultBaseBackoff = 500 * time.Millisecond
	// defaultMaxBackoff 定义频控指数退避单次等待上限，避免长阻塞拖死请求池。
	defaultMaxBackoff = 8 * time.Second
)

// rateLimiter 基于固定最小请求间隔控制 API 速率，确保不触发百度开放平台高频风控。
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func newRateLimiter(tps int) *rateLimiter {
	if tps <= 0 {
		return nil
	}
	return &rateLimiter{
		interval: time.Second / time.Duration(tps),
	}
}

// wait 按平滑令牌间隔等待发送窗口，同时响应 context 取消，不泄露后台定时器。
func (l *rateLimiter) wait(ctx context.Context) error {
	if l == nil || l.interval <= 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	var delay time.Duration
	if l.next.After(now) {
		delay = l.next.Sub(now)
		l.next = l.next.Add(l.interval)
	} else {
		l.next = now.Add(l.interval)
	}
	l.mu.Unlock()

	if delay <= 0 {
		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// apiClient 统一封装百度网盘 HTTP 请求、TPS 限流、Token 单飞续期与错误码重试状态机。
type apiClient struct {
	tenant         string
	tokenKey       string
	cfg            config.BaiduConfig
	store          *store.TokenStore
	httpClient     *http.Client
	dlClient       *http.Client
	limiter        *rateLimiter
	apiBase        string
	oauthBase      string
	uploadBase     string
	userAgent      string
	downloadUA     string
	log            *slog.Logger
	now            func() time.Time
	maxRateRetries int
	baseBackoff    time.Duration
	maxBackoff     time.Duration
}

func newDefaultHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
	}
	// 不设置全局 Client.Timeout，避免大文件流式上传/下载在中途被客户端硬超时中断，生命周期交由 ctx 控制。
	return &http.Client{Transport: transport}
}

func newDownloadClient(base *http.Client) *http.Client {
	clone := *base
	// 百度直链下载常经 302 跳转至 PCS CDN，必须在重定向时保留 User-Agent 与 Range 请求头。
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("baidu: stopped after 10 download redirects")
		}
		if len(via) > 0 {
			if ua := via[0].Header.Get("User-Agent"); ua != "" {
				req.Header.Set("User-Agent", ua)
			}
			if rng := via[0].Header.Get("Range"); rng != "" {
				req.Header.Set("Range", rng)
			}
		}
		return nil
	}
	return &clone
}

// trimBaseURL 规范化基址 URL，去掉首尾空白及末尾多余斜杠以免路径拼接双斜杠。
func trimBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return strings.TrimRight(trimmed, "/")
}

func newAPIClient(tenant, tokenKey string, cfg config.BaiduConfig, tokenStore *store.TokenStore) *apiClient {
	hc := newDefaultHTTPClient()
	ua := strings.TrimSpace(cfg.DownloadUA)
	if ua == "" {
		ua = DefaultUserAgent
	}
	uploadBase := DefaultUploadBase
	if customBase := trimBaseURL(cfg.UploadAPI); customBase != "" {
		uploadBase = customBase
	}
	return &apiClient{
		tenant:         tenant,
		tokenKey:       tokenKey,
		cfg:            cfg,
		store:          tokenStore,
		httpClient:     hc,
		dlClient:       newDownloadClient(hc),
		limiter:        newRateLimiter(cfg.TPSLimit),
		apiBase:        DefaultAPIBase,
		oauthBase:      DefaultOAuthBase,
		uploadBase:     uploadBase,
		userAgent:      DefaultUserAgent,
		downloadUA:     ua,
		log:            slog.Default().With(slog.String("tenant", tenant)),
		now:            func() time.Time { return time.Now().UTC() },
		maxRateRetries: defaultMaxRateRetries,
		baseBackoff:    defaultBaseBackoff,
		maxBackoff:     defaultMaxBackoff,
	}
}

func (c *apiClient) setHTTPClient(hc *http.Client) {
	if hc == nil {
		return
	}
	c.httpClient = hc
	c.dlClient = newDownloadClient(hc)
}

// getAccessToken 通过 TokenStore 获取当前租户凭证（严格按 baidu:<tenant> 键查找，禁止回退旧键 "baidu"）；
// force=true 时触发 singleflight 强制续期。
func (c *apiClient) getAccessToken(ctx context.Context, force bool) (string, error) {
	if c.store == nil {
		return "", errors.New("baidu: token store is nil")
	}
	tok, err := c.store.Refresh(ctx, c.tokenKey, force, c.refreshCallback)
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

type retryState struct {
	usedTok       string
	forcedRefresh bool
	rateAttempt   int
}

// doAPI 执行带凭证注入、TPS 限流、Token 失效强刷重试与频控指数退避的 JSON OpenAPI 请求（默认命中 apiBase）。
func (c *apiClient) doAPI(
	ctx context.Context,
	method string,
	endpoint string,
	query url.Values,
	form url.Values,
	out any,
) error {
	return c.doAPIAt(ctx, c.apiBase, method, endpoint, query, form, out)
}

// doAPIAt 向指定 baseURL 发起 JSON OpenAPI 请求，供主 API 域与 PCS 上传探测域复用同一套重试与限流状态机。
func (c *apiClient) doAPIAt(
	ctx context.Context,
	baseURL string,
	method string,
	endpoint string,
	query url.Values,
	form url.Values,
	out any,
) error {
	var state retryState

	for {
		if err := c.limiter.wait(ctx); err != nil {
			return err
		}
		tok, err := c.getAccessToken(ctx, false)
		if err != nil {
			return err
		}
		state.usedTok = tok

		body, httpCode, reqErr := c.sendAPIRequest(ctx, baseURL, method, endpoint, tok, query, form)
		if reqErr != nil {
			c.log.Error("baidu http request failed", "endpoint", endpoint, "error", reqErr)
			return reqErr
		}

		retry, procErr := c.handleAPIResponse(ctx, endpoint, httpCode, body, out, &state)
		if procErr != nil {
			return procErr
		}
		if !retry {
			return nil
		}
	}
}

func (c *apiClient) sendAPIRequest(
	ctx context.Context,
	baseURL string,
	method string,
	endpoint string,
	accessToken string,
	query url.Values,
	form url.Values,
) ([]byte, int, error) {
	u, err := c.resolveEndpointURL(baseURL, endpoint, query, accessToken)
	if err != nil {
		return nil, 0, err
	}

	var bodyReader io.Reader
	if form != nil {
		encoded := form.Encode()
		bodyReader = strings.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("baidu: build request %s: %w", endpoint, sanitizeURLError(err))
	}
	req.Header.Set("User-Agent", c.userAgent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("baidu: request %s: %w", endpoint, sanitizeURLError(err))
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, maxJSONRespBytes)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("baidu: read response %s: %w", endpoint, err)
	}
	return raw, resp.StatusCode, nil
}

func (c *apiClient) handleAPIResponse(
	ctx context.Context,
	endpoint string,
	httpCode int,
	body []byte,
	out any,
	state *retryState,
) (bool, error) {
	var base baseResp
	jsonOK := json.Unmarshal(body, &base) == nil
	if jsonOK {
		errno, errmsg := base.effectiveErr()
		if errno != 0 {
			apiErr := &APIError{
				Endpoint:  endpoint,
				HTTPCode:  httpCode,
				Errno:     errno,
				ErrMsg:    errmsg,
				RequestID: requestIDString(base.RequestID),
			}
			return c.classifyAndRetryError(ctx, apiErr, state)
		}
	}

	if httpCode == http.StatusTooManyRequests {
		apiErr := &APIError{
			Endpoint: endpoint,
			HTTPCode: httpCode,
			ErrMsg:   truncateSnippet(body),
		}
		return c.classifyAndRetryError(ctx, apiErr, state)
	}

	if httpCode < 200 || httpCode >= 300 {
		apiErr := &APIError{
			Endpoint: endpoint,
			HTTPCode: httpCode,
			ErrMsg:   truncateSnippet(body),
		}
		c.log.Error("baidu api non-2xx response", "endpoint", endpoint, "http", httpCode, "body", apiErr.ErrMsg)
		return false, apiErr
	}

	if !jsonOK {
		c.log.Error("baidu api invalid json response", "endpoint", endpoint, "http", httpCode, "body", truncateSnippet(body))
		return false, fmt.Errorf("baidu api %s invalid json response: %s", endpoint, truncateSnippet(body))
	}

	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			c.log.Error("baidu api decode payload failed", "endpoint", endpoint, "error", err)
			return false, fmt.Errorf("baidu api %s decode response: %w", endpoint, err)
		}
	}
	return false, nil
}

func (c *apiClient) classifyAndRetryError(
	ctx context.Context,
	apiErr *APIError,
	state *retryState,
) (bool, error) {
	if apiErr.IsTokenExpired() {
		// 先检查并发协程是否已将凭证替换为更新版本，避免在途请求晚归触发重复 refresh_token 轮换。
		latestTok, checkErr := c.getAccessToken(ctx, false)
		if checkErr == nil && latestTok != "" && latestTok != state.usedTok {
			return true, nil
		}
		if state.forcedRefresh {
			c.log.Error("baidu token still rejected after forced refresh", "endpoint", apiErr.Endpoint, "errno", apiErr.Errno, "msg", apiErr.ErrMsg)
			return false, apiErr
		}
		c.log.Warn("baidu access token rejected, forcing singleflight refresh", "endpoint", apiErr.Endpoint, "errno", apiErr.Errno, "msg", apiErr.ErrMsg)
		if _, err := c.getAccessToken(ctx, true); err != nil {
			c.log.Error("baidu forced token refresh failed", "endpoint", apiErr.Endpoint, "error", err)
			return false, fmt.Errorf("baidu forced token refresh after errno %d: %w", apiErr.Errno, err)
		}
		state.forcedRefresh = true
		return true, nil
	}

	if apiErr.IsRateLimited() {
		if state.rateAttempt >= c.maxRateRetries {
			c.log.Error("baidu rate limit retries exhausted", "endpoint", apiErr.Endpoint, "errno", apiErr.Errno, "attempts", state.rateAttempt)
			return false, fmt.Errorf("baidu rate limit exceeded after %d retries: %w", c.maxRateRetries, apiErr)
		}
		delay := c.computeBackoff(state.rateAttempt)
		state.rateAttempt++
		c.log.Warn("baidu rate limit hit, backing off before retry",
			"endpoint", apiErr.Endpoint,
			"errno", apiErr.Errno,
			"http", apiErr.HTTPCode,
			"attempt", state.rateAttempt,
			"delay", delay)
		if err := sleepWithContext(ctx, delay); err != nil {
			return false, err
		}
		return true, nil
	}

	if apiErr.IsNotFound() || apiErr.IsAlreadyExists() {
		// WebDAV Stat/PROPFIND 会常规探测不存在的路径（-9），Mkdir 幂等创建父目录也会触发已存在（-8），
		// 二者均属调用方显式处理的预期分支，统一降级为 Debug 记录避免同步日志被 Error 刷屏。
		c.log.Debug("baidu api expected condition",
			"endpoint", apiErr.Endpoint,
			"errno", apiErr.Errno,
			"msg", apiErr.ErrMsg,
			"http", apiErr.HTTPCode,
			"req_id", apiErr.RequestID)
		return false, apiErr
	}

	c.log.Error("baidu api business error",
		"endpoint", apiErr.Endpoint,
		"errno", apiErr.Errno,
		"msg", apiErr.ErrMsg,
		"http", apiErr.HTTPCode,
		"req_id", apiErr.RequestID)
	return false, apiErr
}

// doMultipartPOST 流式提交 PCS superfile2 分片表单，保留与 doAPI 一致的凭证强刷和频控退避语义。
func (c *apiClient) doMultipartPOST(
	ctx context.Context,
	fullBaseURL string,
	endpoint string,
	query url.Values,
	buildBody func() (io.Reader, int64, string, error),
	out any,
) error {
	var state retryState

	for {
		if err := c.limiter.wait(ctx); err != nil {
			return err
		}
		tok, err := c.getAccessToken(ctx, false)
		if err != nil {
			return err
		}
		state.usedTok = tok

		targetURL, err := buildTargetURL(fullBaseURL, endpoint, query, tok)
		if err != nil {
			return err
		}
		bodyReader, contentLen, contentType, err := buildBody()
		if err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bodyReader)
		if err != nil {
			return fmt.Errorf("baidu: build multipart request %s: %w", endpoint, sanitizeURLError(err))
		}
		req.ContentLength = contentLen
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("User-Agent", c.userAgent)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			safeErr := sanitizeURLError(err)
			c.log.Error("baidu multipart upload http failed", "endpoint", endpoint, "error", safeErr)
			return fmt.Errorf("baidu: multipart request %s: %w", endpoint, safeErr)
		}
		raw, readErr := readBoundedBody(resp.Body, maxJSONRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("baidu: read multipart response %s: %w", endpoint, readErr)
		}

		retry, procErr := c.handleAPIResponse(ctx, endpoint, resp.StatusCode, raw, out, &state)
		if procErr != nil {
			return procErr
		}
		if !retry {
			return nil
		}
	}
}

// doPlainGET 发送不经过 access_token 注入的 GET 请求（用于 OAuth2 与在线刷新服务），并强制限制响应大小。
func (c *apiClient) doPlainGET(ctx context.Context, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("baidu: build oauth request: %w", sanitizeURLError(err))
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("baidu: oauth request failed: %w", sanitizeURLError(err))
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, maxJSONRespBytes)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("baidu: read oauth response: %w", err)
	}
	return raw, resp.StatusCode, nil
}

func (c *apiClient) resolveEndpointURL(baseURL, endpoint string, query url.Values, accessToken string) (string, error) {
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		return buildTargetURL("", endpoint, query, accessToken)
	}
	if baseURL == "" {
		baseURL = c.apiBase
	}
	return buildTargetURL(baseURL, endpoint, query, accessToken)
}

func buildTargetURL(base, endpoint string, query url.Values, accessToken string) (string, error) {
	raw := endpoint
	if base != "" {
		raw = strings.TrimRight(base, "/") + "/" + strings.TrimLeft(endpoint, "/")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("baidu: parse url %q: %w", raw, err)
	}
	q := u.Query()
	for k, vals := range query {
		q.Del(k)
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if accessToken != "" {
		q.Set("access_token", accessToken)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *apiClient) computeBackoff(attempt int) time.Duration {
	delay := c.baseBackoff
	if delay <= 0 {
		delay = defaultBaseBackoff
	}
	maxD := c.maxBackoff
	if maxD <= 0 {
		maxD = defaultMaxBackoff
	}
	for i := 0; i < attempt; i++ {
		delay *= 2
		if delay >= maxD {
			return maxD
		}
	}
	if delay > maxD {
		return maxD
	}
	return delay
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	lr := io.LimitReader(r, limit+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes limit", limit)
	}
	return data, nil
}

func truncateSnippet(b []byte) string {
	const maxLen = 256
	s := strings.TrimSpace(string(b))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// limitReadCloser 用于在服务端未按 Range 截断（返回 200）时严格限制向调用方暴露的字节长度，并透传 Close。
type limitReadCloser struct {
	r io.Reader
	c io.Closer
}

func (l *limitReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

func (l *limitReadCloser) Close() error {
	return l.c.Close()
}

// openDownloadStream 通过 filemetas 拿到的直链发起流式读取；必须携带 access_token、User-Agent 与 Range 头。
func (c *apiClient) openDownloadStream(ctx context.Context, dlink, accessToken string, offset, length, fileSize int64) (io.ReadCloser, error) {
	targetURL, err := buildTargetURL("", dlink, nil, accessToken)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("baidu: build download request: %w", sanitizeURLError(err))
	}
	req.Header.Set("User-Agent", c.downloadUA)

	sentRange := false
	if offset > 0 || length > 0 {
		sentRange = true
		req.Header.Set("Range", formatRangeHeader(offset, length, fileSize))
	}

	resp, err := c.dlClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("baidu: download request failed: %w", sanitizeURLError(err))
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		raw, _ := readBoundedBody(resp.Body, 64*1024)
		_ = resp.Body.Close()

		var base baseResp
		if json.Unmarshal(raw, &base) == nil {
			if errno, errmsg := base.effectiveErr(); errno != 0 {
				return nil, &APIError{
					Endpoint:  "dlink",
					HTTPCode:  resp.StatusCode,
					Errno:     errno,
					ErrMsg:    errmsg,
					RequestID: requestIDString(base.RequestID),
				}
			}
		}
		return nil, &APIError{
			Endpoint: "dlink",
			HTTPCode: resp.StatusCode,
			ErrMsg:   truncateSnippet(raw),
		}
	}

	if offset > 0 && resp.StatusCode == http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("baidu: download server ignored Range header (returned 200 for offset=%d)", offset)
	}

	if sentRange && length > 0 && resp.StatusCode == http.StatusOK {
		return &limitReadCloser{
			r: io.LimitReader(resp.Body, length),
			c: resp.Body,
		}, nil
	}
	return resp.Body, nil
}

func formatRangeHeader(offset, length, fileSize int64) string {
	if length <= 0 {
		return fmt.Sprintf("bytes=%d-", offset)
	}
	end := offset + length - 1
	if fileSize > 0 && end >= fileSize {
		end = fileSize - 1
	}
	if end < offset {
		end = offset
	}
	return fmt.Sprintf("bytes=%d-%d", offset, end)
}

// isHTTPUnauthorized 判断下载等未返回标准 JSON 的 401/403 场景，用于触发一次强刷尝试。
func isAuthHTTPFailure(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.IsTokenExpired() {
		return true
	}
	return apiErr.Errno == 0 && (apiErr.HTTPCode == http.StatusUnauthorized || apiErr.HTTPCode == http.StatusForbidden)
}

// isTransientRateFailure 判断下载阶段是否命中频控（429/31034/31066）。
func isTransientRateFailure(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.IsRateLimited()
}

// sensitiveQueryKeys 列出百度 OpenAPI 与 OAuth 请求中不得出现在错误文本或日志里的敏感查询参数。
var sensitiveQueryKeys = []string{"access_token", "refresh_token", "client_secret", "refresh_ui"}

// sanitizeURLError 对标准库返回的 *url.Error 脱敏查询参数中的凭证（如 access_token），
// 防止网络故障时把明文令牌写入错误日志或 /status lastError，同时保留底层错误链供 errors.Is/As 判断。
func sanitizeURLError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	cloned := *urlErr
	cloned.URL = sanitizeURLString(urlErr.URL)
	return &cloned
}

func sanitizeURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	changed := false
	for _, key := range sensitiveQueryKeys {
		if q.Has(key) {
			q.Set(key, "REDACTED")
			changed = true
		}
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}
