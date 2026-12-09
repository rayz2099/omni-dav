package dav

import (
	"path"
	"strings"
	"sync"
	"time"

	"omni-dav/internal/provider"
)

// DefaultCacheTTL 为目录列表短缓存默认过期时间，用于降低 rclone/Finder 高频 PROPFIND 对网盘 API 的限流风险。
const DefaultCacheTTL = 20 * time.Second

type listCacheItem struct {
	entries   []provider.Entry
	byName    map[string]provider.Entry
	expiresAt time.Time
}

type statCacheItem struct {
	entry     provider.Entry
	expiresAt time.Time
}

// ListCache 为 WebDAV 适配层提供带 TTL 的目录列表与元信息缓存。
// 由于百度等网盘单次 List 会返回完整子项元信息，GetStat 可直接复用未过期的父目录缓存，显著减少 Stat 调用。
type ListCache struct {
	mu    sync.RWMutex
	ttl   time.Duration
	now   func() time.Time
	lists map[string]listCacheItem
	stats map[string]statCacheItem
}

// NewListCache 创建目录缓存实例；ttl <= 0 表示禁用缓存，now 为空时默认使用 UTC 时钟。
func NewListCache(ttl time.Duration, now func() time.Time) *ListCache {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &ListCache{
		ttl:   ttl,
		now:   now,
		lists: make(map[string]listCacheItem),
		stats: make(map[string]statCacheItem),
	}
}

// GetList 查询指定目录路径的缓存子项列表；若未命中或已过期返回 false。
func (c *ListCache) GetList(dirPath string) ([]provider.Entry, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	key := cleanPOSIX(dirPath)
	now := c.now()

	c.mu.RLock()
	item, ok := c.lists[key]
	c.mu.RUnlock()
	if !ok || !now.Before(item.expiresAt) {
		return nil, false
	}

	out := make([]provider.Entry, len(item.entries))
	copy(out, item.entries)
	return out, true
}

// SetList 写入目录列表缓存并建立按名称索引，供后续子项 Stat 快速命中。
func (c *ListCache) SetList(dirPath string, entries []provider.Entry) {
	if c == nil || c.ttl <= 0 {
		return
	}
	key := cleanPOSIX(dirPath)
	cloned := make([]provider.Entry, len(entries))
	copy(cloned, entries)

	byName := make(map[string]provider.Entry, len(entries))
	for _, e := range entries {
		name := e.Name
		if name == "" && e.Path != "" {
			name = path.Base(e.Path)
		}
		if name != "" {
			byName[name] = e
		}
	}

	item := listCacheItem{
		entries:   cloned,
		byName:    byName,
		expiresAt: c.now().Add(c.ttl),
	}

	c.mu.Lock()
	c.lists[key] = item
	c.mu.Unlock()
}

// GetStat 查询单文件或目录元信息缓存；优先查单项缓存，其次复用未过期的父目录列表缓存。
func (c *ListCache) GetStat(p string) (*provider.Entry, bool) {
	entry, found, _ := c.LookupStat(p)
	return entry, found
}

// LookupStat 查询单项元信息缓存并支持负向判定：
// 当父目录列表缓存未过期且目标子项不在其中时，返回 definitivelyMissing=true，
// 避免 Finder 频繁探测不存在文件（如缩略图/元数据文件）穿透到网盘 Stat API。
func (c *ListCache) LookupStat(p string) (entry *provider.Entry, found bool, definitivelyMissing bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false, false
	}
	key := cleanPOSIX(p)
	now := c.now()

	c.mu.RLock()
	if item, ok := c.stats[key]; ok && now.Before(item.expiresAt) {
		cp := item.entry
		c.mu.RUnlock()
		return &cp, true, false
	}
	if key != "/" {
		parent := path.Dir(key)
		if lItem, ok := c.lists[parent]; ok && now.Before(lItem.expiresAt) {
			if e, exists := lItem.byName[path.Base(key)]; exists {
				cp := e
				c.mu.RUnlock()
				return &cp, true, false
			}
			c.mu.RUnlock()
			return nil, false, true
		}
	}
	c.mu.RUnlock()
	return nil, false, false
}

// SetStat 写入单项元信息缓存。
func (c *ListCache) SetStat(p string, e *provider.Entry) {
	if c == nil || c.ttl <= 0 || e == nil {
		return
	}
	key := cleanPOSIX(p)
	item := statCacheItem{
		entry:     *e,
		expiresAt: c.now().Add(c.ttl),
	}

	c.mu.Lock()
	c.stats[key] = item
	c.mu.Unlock()
}

// Invalidate 在写操作后立即失效目标路径、其父目录及所有后代缓存，防止客户端读到陈旧目录树。
func (c *ListCache) Invalidate(p string) {
	if c == nil || c.ttl <= 0 {
		return
	}
	key := cleanPOSIX(p)
	parent := path.Dir(key)

	c.mu.Lock()
	defer c.mu.Unlock()

	if key == "/" {
		clear(c.lists)
		clear(c.stats)
		return
	}

	delete(c.lists, key)
	delete(c.stats, key)
	delete(c.lists, parent)
	delete(c.stats, parent)

	prefix := key + "/"
	for k := range c.lists {
		if strings.HasPrefix(k, prefix) {
			delete(c.lists, k)
		}
	}
	for k := range c.stats {
		if strings.HasPrefix(k, prefix) {
			delete(c.stats, k)
		}
	}
}

// InvalidateMove 同时失效移动或重命名操作涉及的源路径与目标路径及其父目录缓存。
func (c *ListCache) InvalidateMove(src, dst string) {
	c.Invalidate(src)
	c.Invalidate(dst)
}

func cleanPOSIX(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimLeft(trimmed, "/"))
}
