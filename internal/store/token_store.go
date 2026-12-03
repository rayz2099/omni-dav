package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// DefaultRefreshWindow 定义提前刷新窗口：距离过期不足 1 小时即视为需要续期，避免临期请求在途中失效。
const DefaultRefreshWindow = time.Hour

// ErrTokenNotFound 表示存储中尚未保存指定 Provider 的凭证，调用方需先通过认证流程写入初始 Token。
var ErrTokenNotFound = errors.New("store: token not found")

// Token 描述单个存储后端的 OAuth2 授权凭证与过期时间信息。
type Token struct {
	Provider     string    `json:"provider"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Clone 返回 Token 的深拷贝，防止调用方在锁外修改内部缓存引用。
func (t *Token) Clone() *Token {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// NeedsRefresh 判断凭证是否已过期、缺失 AccessToken 或处于提前刷新窗口内。
func (t *Token) NeedsRefresh(window time.Duration, now time.Time) bool {
	if t == nil || t.AccessToken == "" || t.ExpiresAt.IsZero() {
		return true
	}
	return !t.ExpiresAt.After(now.Add(window))
}

// Option 用于自定义 TokenStore 的非必需运行参数（如测试时钟与刷新窗口）。
type Option func(*TokenStore)

// WithRefreshWindow 设置提前触发 Token 刷新的时间窗口。
func WithRefreshWindow(d time.Duration) Option {
	return func(s *TokenStore) {
		if d >= 0 {
			s.refreshWindow = d
		}
	}
}

// WithClock 注入自定义时钟函数，便于单元测试精确控制时间推进。
func WithClock(now func() time.Time) Option {
	return func(s *TokenStore) {
		if now != nil {
			s.now = now
		}
	}
}

// WithLogger 注入结构化日志记录器。
func WithLogger(log *slog.Logger) Option {
	return func(s *TokenStore) {
		if log != nil {
			s.log = log
		}
	}
}

// TokenStore 提供并发安全的 OAuth2 Token 持久化存储与单飞刷新控制。
// 通过互斥锁与 singleflight 保证高并发下 refresh_token 轮换不会互相踩踏导致旧凭证失效。
type TokenStore struct {
	mu            sync.Mutex
	sf            singleflight.Group
	path          string
	tokens        map[string]*Token
	refreshWindow time.Duration
	now           func() time.Time
	log           *slog.Logger
}

// NewTokenStore 从指定路径加载已有凭证；若文件尚不存在则初始化空存储，但 JSON 损坏或读取失败会显式报错。
func NewTokenStore(path string, opts ...Option) (*TokenStore, error) {
	if path == "" {
		return nil, errors.New("store: token store path is required")
	}

	s := &TokenStore{
		path:          path,
		tokens:        make(map[string]*Token),
		refreshWindow: DefaultRefreshWindow,
		now:           func() time.Time { return time.Now().UTC() },
		log:           slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path 返回持久化凭证文件路径。
func (s *TokenStore) Path() string {
	return s.path
}

// Get 读取指定 Provider 的凭证副本；不存在时返回 ErrTokenNotFound。
func (s *TokenStore) Get(provider string) (*Token, error) {
	if provider == "" {
		return nil, errors.New("store: provider name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tok, ok := s.tokens[provider]
	if !ok || tok == nil {
		return nil, ErrTokenNotFound
	}
	return tok.Clone(), nil
}

// Save 保存或覆盖指定 Provider 的凭证，并原子落盘（0600 权限）。
func (s *TokenStore) Save(tok *Token) error {
	if tok == nil {
		return errors.New("store: token is nil")
	}
	if tok.Provider == "" {
		return errors.New("store: token provider is required")
	}
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return errors.New("store: token must contain access_token or refresh_token")
	}

	cp := tok.Clone()
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = s.now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev, hadPrev := s.tokens[cp.Provider]
	s.tokens[cp.Provider] = cp
	if err := s.persistLocked(); err != nil {
		// 写盘失败时回滚内存状态，保证内存与磁盘视图始终一致，绝不静默吞错。
		if hadPrev {
			s.tokens[cp.Provider] = prev
		} else {
			delete(s.tokens, cp.Provider)
		}
		return fmt.Errorf("store: save token for %s: %w", cp.Provider, err)
	}
	return nil
}

// Refresh 在凭证临近过期或 force=true 时，通过 singleflight 串行触发回调刷新并原子落盘。
// 之所以不在调用 fn 期间持有互斥锁，是为了避免网络刷新阻塞其他 Provider 的读取与并发写入。
func (s *TokenStore) Refresh(
	ctx context.Context,
	provider string,
	force bool,
	fn func(context.Context, *Token) (*Token, error),
) (*Token, error) {
	if ctx == nil {
		return nil, errors.New("store: context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if provider == "" {
		return nil, errors.New("store: provider name is required")
	}
	if fn == nil {
		return nil, errors.New("store: refresh callback is required")
	}

	s.mu.Lock()
	cur, ok := s.tokens[provider]
	if !ok || cur == nil {
		s.mu.Unlock()
		return nil, ErrTokenNotFound
	}
	if !force && !cur.NeedsRefresh(s.refreshWindow, s.now()) {
		res := cur.Clone()
		s.mu.Unlock()
		return res, nil
	}
	s.mu.Unlock()

	val, err, _ := s.sf.Do(provider, func() (any, error) {
		// 进入 singleflight 后重新读取最新凭证，防止拿到并发刷新前已失效的旧 refresh_token。
		s.mu.Lock()
		latest, exists := s.tokens[provider]
		if !exists || latest == nil {
			s.mu.Unlock()
			return nil, ErrTokenNotFound
		}
		if !force && !latest.NeedsRefresh(s.refreshWindow, s.now()) {
			res := latest.Clone()
			s.mu.Unlock()
			return res, nil
		}
		curCopy := latest.Clone()
		s.mu.Unlock()

		next, refreshErr := fn(ctx, curCopy)
		if refreshErr != nil {
			s.log.Error("token refresh callback failed", "provider", provider, "error", refreshErr)
			return nil, refreshErr
		}
		if next == nil {
			return nil, errors.New("store: refresh callback returned nil token")
		}
		if next.Provider == "" {
			next.Provider = provider
		} else if next.Provider != provider {
			return nil, fmt.Errorf("store: refresh callback returned mismatched provider %q (want %q)", next.Provider, provider)
		}
		if next.AccessToken == "" {
			return nil, errors.New("store: refreshed access_token is empty")
		}
		if next.RefreshToken == "" {
			return nil, errors.New("store: refreshed refresh_token is empty")
		}

		stored := next.Clone()
		stored.UpdatedAt = s.now()

		s.mu.Lock()
		prev := s.tokens[provider]
		s.tokens[provider] = stored
		persistErr := s.persistLocked()
		if persistErr != nil {
			s.tokens[provider] = prev
			s.mu.Unlock()
			s.log.Error("failed to persist refreshed token", "provider", provider, "error", persistErr)
			return nil, fmt.Errorf("store: persist refreshed token for %s: %w", provider, persistErr)
		}
		s.mu.Unlock()

		s.log.Info("token refreshed and persisted", "provider", provider, "expires_at", stored.ExpiresAt)
		return stored.Clone(), nil
	})
	if err != nil {
		return nil, err
	}

	tok, ok := val.(*Token)
	if !ok {
		return nil, errors.New("store: unexpected singleflight result type")
	}
	return tok.Clone(), nil
}

func (s *TokenStore) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: read token file %s: %w", s.path, err)
	}

	loaded := make(map[string]*Token)
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("store: decode token file %s: %w", s.path, err)
	}

	for name, tok := range loaded {
		if tok == nil {
			return fmt.Errorf("store: token entry for %q is null in %s", name, s.path)
		}
		if tok.Provider == "" {
			tok.Provider = name
		}
		s.tokens[name] = tok.Clone()
	}
	return nil
}

// persistLocked 通过临时文件 + fsync + os.Rename 原子替换持久化文件，防止进程崩溃导致 tokens.json 截断损坏。
func (s *TokenStore) persistLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(s.tokens, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tokens: %w", err)
	}
	data = append(data, '\n')

	base := filepath.Base(s.path)
	tmp, err := os.CreateTemp(dir, base+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}
