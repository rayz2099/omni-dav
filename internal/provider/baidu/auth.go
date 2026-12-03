package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"omni-dav/internal/store"
)

func (c *apiClient) refreshCallback(ctx context.Context, cur *store.Token) (*store.Token, error) {
	if cur == nil || strings.TrimSpace(cur.RefreshToken) == "" {
		return nil, errors.New("baidu: cannot refresh token without refresh_token")
	}
	return c.refreshTokenWithString(ctx, cur.RefreshToken)
}

func (c *apiClient) refreshTokenWithString(ctx context.Context, refreshToken string) (*store.Token, error) {
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return nil, errors.New("baidu: refresh_token is empty")
	}
	if c.cfg.EffectiveUseOnlineAPI() {
		return c.refreshViaOnlineAPI(ctx, rt)
	}
	return c.refreshViaOAuth(ctx, rt)
}

// refreshViaOnlineAPI 调用 OpenList 托管（或自定义配置）的在线续期接口换取新令牌。
// 之所以支持该模式，是为了让个人用户无需自行申请百度开发者 AppKey 即可自动续期；
// 若接口返回 text 错误字段或空凭证，必须显式返回错误以便用户重新授权，绝不静默降级。
func (c *apiClient) refreshViaOnlineAPI(ctx context.Context, refreshToken string) (*store.Token, error) {
	rawBase := strings.TrimSpace(c.cfg.OnlineAPIURL)
	if rawBase == "" {
		rawBase = DefaultOnlineAPIURL
	}
	u, err := url.Parse(rawBase)
	if err != nil {
		return nil, fmt.Errorf("baidu: invalid onlineAPIURL %q: %w", rawBase, err)
	}
	q := u.Query()
	q.Set("refresh_ui", refreshToken)
	q.Set("server_use", "true")
	q.Set("driver_txt", "baiduyun_go")
	u.RawQuery = q.Encode()

	raw, status, err := c.doPlainGET(ctx, u.String())
	if err != nil {
		return nil, err
	}

	var resp OAuthTokenResp
	if decErr := json.Unmarshal(raw, &resp); decErr != nil {
		c.log.Error("baidu online renewapi invalid json", "http", status, "body", truncateSnippet(raw))
		return nil, fmt.Errorf("baidu online renewapi invalid json (http %d): %w", status, decErr)
	}

	if resp.Text != "" {
		c.log.Error("baidu online renewapi returned error text", "http", status, "text", resp.Text)
		return nil, fmt.Errorf("baidu online renewapi error: %s", resp.Text)
	}
	if resp.Error != "" {
		c.log.Error("baidu online renewapi oauth error", "http", status, "error", resp.Error, "desc", resp.ErrorDescription)
		return nil, fmt.Errorf("baidu online renewapi error %s: %s", resp.Error, resp.ErrorDescription)
	}
	if status < 200 || status >= 300 {
		c.log.Error("baidu online renewapi http error", "http", status, "body", truncateSnippet(raw))
		return nil, fmt.Errorf("baidu online renewapi failed with http %d: %s", status, truncateSnippet(raw))
	}

	return c.buildStoredToken("onlineAPI", &resp)
}

// refreshViaOAuth 使用自建百度开放平台应用的 client_id/client_secret 直接刷新令牌。
func (c *apiClient) refreshViaOAuth(ctx context.Context, refreshToken string) (*store.Token, error) {
	if strings.TrimSpace(c.cfg.ClientID) == "" || strings.TrimSpace(c.cfg.ClientSecret) == "" {
		return nil, errors.New("baidu: clientID and clientSecret are required when useOnlineAPI is false")
	}

	endpoint := strings.TrimRight(c.oauthBase, "/") + "/oauth/2.0/token"
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("baidu: parse oauth url: %w", err)
	}
	q := u.Query()
	q.Set("grant_type", "refresh_token")
	q.Set("refresh_token", refreshToken)
	q.Set("client_id", c.cfg.ClientID)
	q.Set("client_secret", c.cfg.ClientSecret)
	u.RawQuery = q.Encode()

	raw, status, err := c.doPlainGET(ctx, u.String())
	if err != nil {
		return nil, err
	}

	var resp OAuthTokenResp
	if decErr := json.Unmarshal(raw, &resp); decErr != nil {
		c.log.Error("baidu oauth refresh invalid json", "http", status, "body", truncateSnippet(raw))
		return nil, fmt.Errorf("baidu oauth refresh invalid json (http %d): %w", status, decErr)
	}

	if resp.Error != "" {
		c.log.Error("baidu oauth refresh failed", "http", status, "error", resp.Error, "desc", resp.ErrorDescription)
		return nil, fmt.Errorf("baidu oauth refresh error %s: %s", resp.Error, resp.ErrorDescription)
	}
	if status < 200 || status >= 300 {
		c.log.Error("baidu oauth refresh http error", "http", status, "body", truncateSnippet(raw))
		return nil, fmt.Errorf("baidu oauth refresh failed with http %d: %s", status, truncateSnippet(raw))
	}

	return c.buildStoredToken("oauth2", &resp)
}

func (c *apiClient) buildStoredToken(source string, resp *OAuthTokenResp) (*store.Token, error) {
	if strings.TrimSpace(resp.AccessToken) == "" {
		return nil, fmt.Errorf("baidu %s returned empty access_token", source)
	}
	if strings.TrimSpace(resp.RefreshToken) == "" {
		return nil, fmt.Errorf("baidu %s returned empty refresh_token", source)
	}

	now := c.now()
	var expiresAt time.Time
	if resp.ExpiresIn > 0 {
		expiresAt = now.Add(time.Duration(resp.ExpiresIn) * time.Second)
	} else {
		// 部分在线刷新服务可能省略 expires_in 字段，显式打日志并按百度标准 30 天周期估算过期时间，避免每次请求重复触发刷新。
		c.log.Warn("baidu token response missing expires_in, using 30d validity estimate", "source", source)
		expiresAt = now.Add(DefaultTokenValidity)
	}

	return &store.Token{
		Provider:     c.tokenKey,
		AccessToken:  resp.AccessToken,
		RefreshToken: resp.RefreshToken,
		ExpiresAt:    expiresAt,
		UpdatedAt:    now,
	}, nil
}

// fetchUInfoWithToken 直接使用给定 access_token 请求 uinfo，用于在写入 TokenStore 前完成实效性校验。
func (c *apiClient) fetchUInfoWithToken(ctx context.Context, accessToken string) (*UInfoResp, error) {
	q := url.Values{}
	q.Set("method", "uinfo")

	raw, httpCode, err := c.sendAPIRequest(ctx, c.apiBase, http.MethodGet, "/rest/2.0/xpan/nas", accessToken, q, nil)
	if err != nil {
		return nil, err
	}

	var resp UInfoResp
	if decErr := json.Unmarshal(raw, &resp); decErr != nil {
		return nil, fmt.Errorf("baidu uinfo invalid json (http %d): %w", httpCode, decErr)
	}
	if errno, errmsg := resp.effectiveErr(); errno != 0 {
		return nil, &APIError{
			Endpoint:  "/rest/2.0/xpan/nas?method=uinfo",
			HTTPCode:  httpCode,
			Errno:     errno,
			ErrMsg:    errmsg,
			RequestID: requestIDString(resp.RequestID),
		}
	}
	if httpCode < 200 || httpCode >= 300 {
		return nil, &APIError{
			Endpoint: "/rest/2.0/xpan/nas?method=uinfo",
			HTTPCode: httpCode,
			ErrMsg:   truncateSnippet(raw),
		}
	}
	return &resp, nil
}

// fetchUInfo 通过 TokenStore 统一通道拉取账号会员类型与基本信息。
func (c *apiClient) fetchUInfo(ctx context.Context) (*UInfoResp, error) {
	q := url.Values{}
	q.Set("method", "uinfo")

	var resp UInfoResp
	if err := c.doAPI(ctx, http.MethodGet, "/rest/2.0/xpan/nas", q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AuthWithRefreshToken 接收用户提供的 refresh_token，立即刷新并通过 uinfo 验活后再写入 TokenStore。
// 之所以先验活再落盘，是为了防止无效或被吊销的凭证污染本地 tokens.json。
func (p *Provider) AuthWithRefreshToken(ctx context.Context, refreshToken string) (*store.Token, *UInfoResp, error) {
	if ctx == nil {
		return nil, nil, errors.New("baidu: context is required")
	}
	tok, err := p.client.refreshTokenWithString(ctx, refreshToken)
	if err != nil {
		return nil, nil, err
	}

	uinfo, err := p.client.fetchUInfoWithToken(ctx, tok.AccessToken)
	if err != nil {
		p.client.log.Error("baidu uinfo verification failed after refresh", "error", err)
		return nil, nil, fmt.Errorf("baidu verify refreshed token via uinfo: %w", err)
	}

	if err := p.client.store.Save(tok); err != nil {
		return nil, nil, err
	}
	p.applyVIPPartSize(uinfo.VIPType)
	p.client.log.Info("baidu token authenticated and persisted",
		slog.Int64("uk", uinfo.UK),
		slog.Int("vip_type", uinfo.VIPType),
		slog.Time("expires_at", tok.ExpiresAt))
	return tok.Clone(), uinfo, nil
}

// StartDeviceAuth 发起百度 OAuth2 Device Code 授权流，返回供终端展示的验证地址与用户码。
func (p *Provider) StartDeviceAuth(ctx context.Context) (*DeviceCodeResp, error) {
	if ctx == nil {
		return nil, errors.New("baidu: context is required")
	}
	if strings.TrimSpace(p.client.cfg.ClientID) == "" || strings.TrimSpace(p.client.cfg.ClientSecret) == "" {
		return nil, errors.New("baidu: device code auth requires baidu.clientID and baidu.clientSecret")
	}

	endpoint := strings.TrimRight(p.client.oauthBase, "/") + "/oauth/2.0/device/code"
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("baidu: parse device code url: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "device_code")
	q.Set("client_id", p.client.cfg.ClientID)
	q.Set("scope", "basic,netdisk")
	u.RawQuery = q.Encode()

	raw, status, err := p.client.doPlainGET(ctx, u.String())
	if err != nil {
		return nil, err
	}

	var resp DeviceCodeResp
	if decErr := json.Unmarshal(raw, &resp); decErr != nil {
		return nil, fmt.Errorf("baidu device code invalid json (http %d): %w", status, decErr)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("baidu device code error %s: %s", resp.Error, resp.ErrorDescription)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("baidu device code failed with http %d: %s", status, truncateSnippet(raw))
	}
	if resp.DeviceCode == "" || resp.UserCode == "" || resp.VerificationURL == "" {
		return nil, errors.New("baidu device code response missing required fields")
	}
	if resp.Interval <= 0 {
		resp.Interval = 5
	}
	return &resp, nil
}

// PollDeviceAuth 按百度指定的轮询间隔换取设备授权令牌，验活 uinfo 后原子持久化至 TokenStore。
func (p *Provider) PollDeviceAuth(ctx context.Context, dc *DeviceCodeResp) (*store.Token, *UInfoResp, error) {
	if ctx == nil {
		return nil, nil, errors.New("baidu: context is required")
	}
	if dc == nil || strings.TrimSpace(dc.DeviceCode) == "" {
		return nil, nil, errors.New("baidu: device code payload is required")
	}
	if strings.TrimSpace(p.client.cfg.ClientID) == "" || strings.TrimSpace(p.client.cfg.ClientSecret) == "" {
		return nil, nil, errors.New("baidu: device code auth requires baidu.clientID and baidu.clientSecret")
	}

	pollCtx := ctx
	if dc.ExpiresIn > 0 {
		var cancel context.CancelFunc
		pollCtx, cancel = context.WithTimeout(ctx, time.Duration(dc.ExpiresIn)*time.Second)
		defer cancel()
	}

	interval := time.Duration(dc.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if p.devicePollInterval > 0 {
		interval = p.devicePollInterval
	}

	endpoint := strings.TrimRight(p.client.oauthBase, "/") + "/oauth/2.0/token"
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("baidu: parse token url: %w", err)
	}
	q := u.Query()
	q.Set("grant_type", "device_token")
	q.Set("code", dc.DeviceCode)
	q.Set("client_id", p.client.cfg.ClientID)
	q.Set("client_secret", p.client.cfg.ClientSecret)
	u.RawQuery = q.Encode()
	pollURL := u.String()

	for {
		if err := sleepWithContext(pollCtx, interval); err != nil {
			return nil, nil, fmt.Errorf("baidu device auth aborted: %w", err)
		}

		raw, status, reqErr := p.client.doPlainGET(pollCtx, pollURL)
		if reqErr != nil {
			return nil, nil, reqErr
		}

		var resp OAuthTokenResp
		if decErr := json.Unmarshal(raw, &resp); decErr != nil {
			return nil, nil, fmt.Errorf("baidu device token invalid json (http %d): %w", status, decErr)
		}

		switch resp.Error {
		case "":
			if status < 200 || status >= 300 {
				return nil, nil, fmt.Errorf("baidu device token failed with http %d: %s", status, truncateSnippet(raw))
			}
			tok, err := p.client.buildStoredToken("device_token", &resp)
			if err != nil {
				return nil, nil, err
			}
			uinfo, err := p.client.fetchUInfoWithToken(pollCtx, tok.AccessToken)
			if err != nil {
				return nil, nil, fmt.Errorf("baidu verify device token via uinfo: %w", err)
			}
			if err := p.client.store.Save(tok); err != nil {
				return nil, nil, err
			}
			p.applyVIPPartSize(uinfo.VIPType)
			p.client.log.Info("baidu device auth succeeded",
				slog.Int64("uk", uinfo.UK),
				slog.Int("vip_type", uinfo.VIPType),
				slog.Time("expires_at", tok.ExpiresAt))
			return tok.Clone(), uinfo, nil
		case "authorization_pending":
			continue
		case "slow_down":
			if p.devicePollInterval == 0 {
				interval += 5 * time.Second
			}
			continue
		default:
			return nil, nil, fmt.Errorf("baidu device token error %s: %s", resp.Error, resp.ErrorDescription)
		}
	}
}
