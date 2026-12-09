package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"omni-dav/internal/provider"
)

const (
	readCacheCopyBufBytes = 64 * 1024
	readCacheFetchTimeout = 5 * time.Minute
	readCacheMtimeStep    = time.Minute
)

// ReadCacheOption 用于测试或特殊场景定制 ReadCache 的时钟等行为。
type ReadCacheOption func(*ReadCache)

// WithReadCacheClock 注入自定义时钟，便于单元测试稳定验证 LRU 淘汰顺序。
func WithReadCacheClock(now func() time.Time) ReadCacheOption {
	return func(c *ReadCache) {
		if now != nil {
			c.now = now
		}
	}
}

type diskCacheItem struct {
	key            string
	path           string
	size           int64
	lastAccess     time.Time
	lastMtimeTouch time.Time
}

// ReadCache 提供基于本地磁盘与 LRU 淘汰策略的持久化读缓存。
// 主要用于 macOS Finder 浏览照片或触发 QuickLook 缩略图时，将单文件整包流式落盘复用，
// 避免并发 Range 探测反复穿透百度网盘直链触发限流，同时严格控制内存占用（仅 64KB 拷贝缓冲）。
type ReadCache struct {
	dir          string
	maxBytes     int64
	maxFileBytes int64

	mu         sync.Mutex
	items      map[string]*diskCacheItem
	totalBytes int64

	sf  singleflight.Group
	log *slog.Logger
	now func() time.Time
}

// NewReadCache 初始化磁盘读缓存并扫描已有缓存文件恢复 LRU 索引；maxSizeMB <= 0 时禁用缓存并返回 (nil, nil)。
func NewReadCache(dir string, maxSizeMB, maxFileSizeMB int, log *slog.Logger, opts ...ReadCacheOption) (*ReadCache, error) {
	if maxSizeMB <= 0 {
		return nil, nil
	}
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return nil, errors.New("dav: read cache dir is required when maxSizeMB > 0")
	}
	if maxFileSizeMB <= 0 {
		maxFileSizeMB = min(64, maxSizeMB)
	}
	if maxFileSizeMB > maxSizeMB {
		return nil, fmt.Errorf("dav: read cache maxFileSizeMB (%d) exceeds maxSizeMB (%d)", maxFileSizeMB, maxSizeMB)
	}
	if log == nil {
		log = slog.Default()
	}

	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, fmt.Errorf("dav: create read cache dir %q: %w", cleanDir, err)
	}

	rc := &ReadCache{
		dir:          cleanDir,
		maxBytes:     int64(maxSizeMB) * 1024 * 1024,
		maxFileBytes: int64(maxFileSizeMB) * 1024 * 1024,
		items:        make(map[string]*diskCacheItem),
		log:          log,
		now:          func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(rc)
		}
	}

	if err := rc.scanExisting(); err != nil {
		return nil, err
	}
	return rc, nil
}

// scanExisting 在启动期清理残留临时文件并从磁盘现有缓存文件重建大小与 LRU 时间戳索引。
func (c *ReadCache) scanExisting() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return fmt.Errorf("dav: scan read cache dir %q: %w", c.dir, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, de := range entries {
		name := de.Name()
		fullPath := filepath.Join(c.dir, name)
		if strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(fullPath)
			continue
		}
		if de.IsDir() {
			continue
		}
		info, statErr := de.Info()
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("dav: stat read cache file %q: %w", fullPath, statErr)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		sz := info.Size()
		if sz > c.maxFileBytes {
			// 配置收紧单文件上限后，启动时顺带清理超限旧缓存文件。
			_ = os.Remove(fullPath)
			continue
		}
		mt := info.ModTime().UTC()
		c.items[name] = &diskCacheItem{
			key:            name,
			path:           fullPath,
			size:           sz,
			lastAccess:     mt,
			lastMtimeTouch: mt,
		}
		c.totalBytes += sz
	}

	c.evictLocked("")
	return nil
}

// CacheKey 基于租户、远端路径、ETag、文件大小与修改时间生成内容版本绑定键，远端变更后自动失效旧缓存。
func (c *ReadCache) CacheKey(tenant, remotePath string, entry provider.Entry) string {
	raw := tenant + "\x00" + cleanPOSIX(remotePath) + "\x00" + entry.ETag + "\x00" +
		strconv.FormatInt(entry.Size, 10) + "\x00" + strconv.FormatInt(entry.ModTime.UnixNano(), 10)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// Open 尝试从本地磁盘缓存打开目标文件；若未命中则通过 singleflight 拉取一次远端流并校验完整写入磁盘后返回只读句柄。
// 返回值 cached=false 且 err=nil 表示该文件超出缓存条件（如目录、空文件或超过 maxFileBytes），调用方应直连流式读取。
func (c *ReadCache) Open(
	ctx context.Context,
	tenant, remotePath string,
	entry provider.Entry,
	fetch func(context.Context) (io.ReadCloser, error),
) (*os.File, bool, error) {
	if c == nil || entry.IsDir || entry.Size <= 0 || entry.Size > c.maxFileBytes {
		return nil, false, nil
	}

	key := c.CacheKey(tenant, remotePath, entry)
	finalPath := filepath.Join(c.dir, key)

	if f, ok, err := c.openCached(key); err != nil {
		return nil, false, err
	} else if ok {
		return f, true, nil
	}

	if fetch == nil {
		return nil, false, errors.New("dav: read cache fetch function is nil")
	}

	_, err, _ := c.sf.Do(key, func() (any, error) {
		if c.hasValidItem(key, finalPath, entry.Size) {
			return finalPath, nil
		}

		// 脱离单个 HTTP Range 请求取消信号，避免 QuickLook 探测中断导致整张图片拉取白费。
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readCacheFetchTimeout)
		defer cancel()

		rc, fetchErr := fetch(fetchCtx)
		if fetchErr != nil {
			return nil, fetchErr
		}
		defer rc.Close()

		tmp, tmpErr := os.CreateTemp(c.dir, "fill-*.tmp")
		if tmpErr != nil {
			return nil, fmt.Errorf("dav: create read cache temp file: %w", tmpErr)
		}
		tmpPath := tmp.Name()
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
			}
		}()

		buf := make([]byte, readCacheCopyBufBytes)
		written, copyErr := io.CopyBuffer(tmp, rc, buf)
		if copyErr != nil {
			return nil, fmt.Errorf("dav: stream into read cache %s: %w", remotePath, copyErr)
		}
		if written != entry.Size {
			return nil, fmt.Errorf("dav: read cache size mismatch for %s: got %d, want %d", remotePath, written, entry.Size)
		}
		if closeErr := tmp.Close(); closeErr != nil {
			return nil, fmt.Errorf("dav: close read cache temp file: %w", closeErr)
		}
		now := c.now()
		_ = os.Chtimes(tmpPath, now, now)
		if renErr := os.Rename(tmpPath, finalPath); renErr != nil {
			return nil, fmt.Errorf("dav: commit read cache file: %w", renErr)
		}
		cleanupTmp = false

		c.mu.Lock()
		if old, exists := c.items[key]; exists {
			c.totalBytes -= old.size
			delete(c.items, key)
		}
		c.items[key] = &diskCacheItem{
			key:            key,
			path:           finalPath,
			size:           written,
			lastAccess:     now,
			lastMtimeTouch: now,
		}
		c.totalBytes += written
		c.evictLocked(key)
		c.mu.Unlock()

		return finalPath, nil
	})
	if err != nil {
		return nil, false, err
	}

	f, openErr := os.Open(finalPath)
	if openErr != nil {
		return nil, false, fmt.Errorf("dav: open committed read cache file: %w", openErr)
	}
	return f, true, nil
}

func (c *ReadCache) openCached(key string) (*os.File, bool, error) {
	c.mu.Lock()
	item, ok := c.items[key]
	c.mu.Unlock()
	if !ok {
		return nil, false, nil
	}

	f, err := os.Open(item.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.mu.Lock()
			if cur, exists := c.items[key]; exists && cur == item {
				c.totalBytes -= cur.size
				delete(c.items, key)
			}
			c.mu.Unlock()
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("dav: open cached file %q: %w", item.path, err)
	}

	now := c.now()
	needChtimes := false
	c.mu.Lock()
	if cur, exists := c.items[key]; exists && cur == item {
		cur.lastAccess = now
		if now.Sub(cur.lastMtimeTouch) >= readCacheMtimeStep {
			cur.lastMtimeTouch = now
			needChtimes = true
		}
	}
	c.mu.Unlock()

	if needChtimes {
		_ = os.Chtimes(item.path, now, now)
	}
	return f, true, nil
}

func (c *ReadCache) hasValidItem(key, finalPath string, expectedSize int64) bool {
	c.mu.Lock()
	_, ok := c.items[key]
	c.mu.Unlock()
	if !ok {
		return false
	}
	info, err := os.Stat(finalPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != expectedSize {
		return false
	}
	return true
}

func (c *ReadCache) evictLocked(pinnedKey string) {
	for c.totalBytes > c.maxBytes && len(c.items) > 0 {
		var oldest *diskCacheItem
		for _, item := range c.items {
			if item.key == pinnedKey {
				continue
			}
			if oldest == nil || item.lastAccess.Before(oldest.lastAccess) ||
				(item.lastAccess.Equal(oldest.lastAccess) && item.key < oldest.key) {
				oldest = item
			}
		}
		if oldest == nil {
			return
		}
		if err := os.Remove(oldest.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("evict read cache file failed", "path", oldest.path, "err", err)
		}
		c.totalBytes -= oldest.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		delete(c.items, oldest.key)
	}
}
