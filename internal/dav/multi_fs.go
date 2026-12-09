package dav

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/webdav"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
)

// MultiOption 用于定制 MultiFS 的只读保护与 macOS 元数据探测过滤等全局策略。
type MultiOption func(*MultiFS)

// WithMultiReadOnly 设置多租户 WebDAV 根文件系统的全局只读模式。
func WithMultiReadOnly(ro bool) MultiOption {
	return func(m *MultiFS) {
		m.readOnly = ro
	}
}

// WithMultiIgnoreAppleJunk 控制是否在多租户路由层提前拦截 Finder 元数据探测文件。
func WithMultiIgnoreAppleJunk(ignore bool) MultiOption {
	return func(m *MultiFS) {
		m.ignoreAppleJunk = ignore
	}
}

// MultiFS 将多个租户的 *FS 聚合为单一 webdav.FileSystem，在根路径下按 /<tenant>/... 提供强隔离路由。
// 根路径 / 仅作为只读虚拟目录列举租户列表，防止客户端误写入或跨租户移动破坏账号边界。
type MultiFS struct {
	tenants         map[string]*FS
	names           []string
	bootTime        time.Time
	readOnly        bool
	ignoreAppleJunk bool
	log             *slog.Logger
}

// NewMultiFS 构造多租户 WebDAV 文件系统；要求至少包含一个合法租户且映射键与租户实例一致。
func NewMultiFS(tenants map[string]*FS, log *slog.Logger, opts ...MultiOption) (*MultiFS, error) {
	if len(tenants) == 0 {
		return nil, errors.New("dav: at least one tenant fs is required")
	}
	if log == nil {
		log = slog.Default()
	}

	copied := make(map[string]*FS, len(tenants))
	names := make([]string, 0, len(tenants))
	for name, tfs := range tenants {
		if err := config.ValidateTenantName(name); err != nil {
			return nil, fmt.Errorf("dav: invalid tenant %q: %w", name, err)
		}
		if tfs == nil {
			return nil, fmt.Errorf("dav: tenant %q fs is nil", name)
		}
		if tfs.tenant != "" && tfs.tenant != name {
			return nil, fmt.Errorf("dav: tenant key %q mismatches fs tenant %q", name, tfs.tenant)
		}
		copied[name] = tfs
		names = append(names, name)
	}
	sort.Strings(names)

	m := &MultiFS{
		tenants:         copied,
		names:           names,
		bootTime:        time.Now().UTC(),
		ignoreAppleJunk: true,
		log:             log,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// TenantNames 返回按字典序排列的全部已挂载租户名称副本。
func (m *MultiFS) TenantNames() []string {
	if m == nil {
		return nil
	}
	out := make([]string, len(m.names))
	copy(out, m.names)
	return out
}

// TenantFS 返回指定租户对应的底层 *FS，未找到时返回 false。
func (m *MultiFS) TenantFS(tenant string) (*FS, bool) {
	if m == nil {
		return nil, false
	}
	tfs, ok := m.tenants[tenant]
	return tfs, ok
}

// InvalidateCache 仅失效指定租户的目录列表与元信息缓存，避免单租户写入影响其他租户缓存命中率。
func (m *MultiFS) InvalidateCache(tenant, remotePath string) {
	if m == nil {
		return
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return
	}
	tfs.InvalidateCache(remotePath)
}

// Mkdir 将目录创建路由至对应租户；禁止在根路径 / 或租户根 /<tenant> 上执行写操作。
func (m *MultiFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if m.readOnly || (m.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot || sub == "/" {
		m.log.Warn("refusing mkdir on multi-tenant root or tenant root", "path", name)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return os.ErrNotExist
	}
	return tfs.Mkdir(ctx, sub, perm)
}

// OpenFile 处理多租户根列举与租户子树读写；根路径与租户根本身禁止任何写入模式打开。
func (m *MultiFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0
	if isWrite && m.readOnly {
		return nil, os.ErrPermission
	}
	if m.ignoreAppleJunk && isAppleJunkPath(name) {
		if isWrite {
			return nil, os.ErrPermission
		}
		return nil, os.ErrNotExist
	}
	tenant, sub, isRoot := splitTenantPath(name)

	if isRoot {
		if isWrite {
			return nil, os.ErrPermission
		}
		children := make([]os.FileInfo, 0, len(m.names))
		for _, tName := range m.names {
			children = append(children, m.virtualDirInfo(tName))
		}
		return newVirtualDirFile(m.virtualDirInfo("/"), children), nil
	}

	tfs, ok := m.tenants[tenant]
	if !ok {
		return nil, os.ErrNotExist
	}
	if sub == "/" {
		if isWrite {
			return nil, os.ErrPermission
		}
		inner, err := tfs.OpenFile(ctx, "/", flag, perm)
		if err != nil {
			return nil, err
		}
		return &tenantRootFile{
			File: inner,
			info: m.virtualDirInfo(tenant),
		}, nil
	}
	return tfs.OpenFile(ctx, sub, flag, perm)
}

// RemoveAll 将删除路由至对应租户；禁止删除根路径 / 或已配置的租户根 /<tenant>。
func (m *MultiFS) RemoveAll(ctx context.Context, name string) error {
	if m.readOnly || (m.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot {
		m.log.Warn("refusing to remove multi-tenant root", "path", name)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return os.ErrNotExist
	}
	if sub == "/" {
		m.log.Warn("refusing to remove tenant root", "tenant", tenant, "path", name)
		return os.ErrPermission
	}
	return tfs.RemoveAll(ctx, sub)
}

// Rename 仅允许在同一租户内执行移动/重命名，显式拒绝跨租户 MOVE 与针对根/租户根的改名。
func (m *MultiFS) Rename(ctx context.Context, oldName, newName string) error {
	if m.readOnly || (m.ignoreAppleJunk && (isAppleJunkPath(oldName) || isAppleJunkPath(newName))) {
		return os.ErrPermission
	}
	oldTenant, oldSub, oldIsRoot := splitTenantPath(oldName)
	newTenant, newSub, newIsRoot := splitTenantPath(newName)

	if oldIsRoot || newIsRoot || oldSub == "/" || newSub == "/" {
		return os.ErrPermission
	}
	if oldTenant != newTenant {
		m.log.Warn("refusing cross-tenant webdav rename",
			"srcTenant", oldTenant,
			"dstTenant", newTenant,
			"src", oldName,
			"dst", newName,
		)
		return os.ErrPermission
	}
	tfs, ok := m.tenants[oldTenant]
	if !ok {
		return os.ErrNotExist
	}
	return tfs.Rename(ctx, oldSub, newSub)
}

// Stat 返回根虚拟目录、租户虚拟目录或委托目标租户查询子路径元信息。
func (m *MultiFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if m.ignoreAppleJunk && isAppleJunkPath(name) {
		return nil, os.ErrNotExist
	}
	tenant, sub, isRoot := splitTenantPath(name)
	if isRoot {
		return m.virtualDirInfo("/"), nil
	}
	tfs, ok := m.tenants[tenant]
	if !ok {
		return nil, os.ErrNotExist
	}
	if sub == "/" {
		return m.virtualDirInfo(tenant), nil
	}
	return tfs.Stat(ctx, sub)
}

func (m *MultiFS) virtualDirInfo(name string) os.FileInfo {
	return &davFileInfo{
		entry: provider.Entry{
			Name:    name,
			IsDir:   true,
			ModTime: m.bootTime,
		},
	}
}

// tenantRootFile 包装租户根打开句柄，使其 Stat 返回租户名而非底层 "/"，确保 PROPFIND displayname 准确。
type tenantRootFile struct {
	webdav.File
	info os.FileInfo
}

func (f *tenantRootFile) Stat() (os.FileInfo, error) {
	return f.info, nil
}

// NewMultiHandler 构建多租户 WebDAV HTTP 处理器：拦截 COPY 以优先执行同租户服务端直拷，并显式拒绝跨租户 COPY（403）。
func NewMultiHandler(prefix string, mfs *MultiFS, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	cleanPrefix := cleanPOSIX(prefix)
	if cleanPrefix == "/" {
		cleanPrefix = ""
	}
	inner := &webdav.Handler{
		Prefix:     cleanPrefix,
		FileSystem: mfs,
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if err != nil && !os.IsNotExist(err) {
				log.Error("webdav request failed", "method", r.Method, "path", r.URL.Path, "err", err)
			}
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebDAVWriteMethod(r.Method) {
			if mfs.readOnly {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			if mfs.ignoreAppleJunk {
				if sub, ok := stripURLPrefix(r.URL.Path, cleanPrefix); ok && isAppleJunkPath(sub) {
					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
			}
		}
		switch r.Method {
		case "COPY":
			if handled := handleMultiServerCopy(w, r, mfs, cleanPrefix, log); handled {
				return
			}
		case "MOVE":
			if handled := handleMultiMoveGuard(w, r, mfs, cleanPrefix, log); handled {
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// handleMultiMoveGuard 在进入 webdav.Handler 前显式拦截跨租户或针对根/租户根的 MOVE，确保统一返回 HTTP 403 Forbidden。
func handleMultiMoveGuard(w http.ResponseWriter, r *http.Request, mfs *MultiFS, prefix string, log *slog.Logger) bool {
	hdr := r.Header.Get("Destination")
	if hdr == "" {
		return false
	}
	u, err := url.Parse(hdr)
	if err != nil {
		return false
	}
	if u.Host != "" && u.Host != r.Host {
		return false
	}
	srcRaw, okSrc := stripURLPrefix(r.URL.Path, prefix)
	dstRaw, okDst := stripURLPrefix(u.Path, prefix)
	if !okSrc || !okDst {
		return false
	}
	srcTenant, srcSub, srcIsRoot := splitTenantPath(srcRaw)
	dstTenant, dstSub, dstIsRoot := splitTenantPath(dstRaw)
	if srcIsRoot || dstIsRoot || srcSub == "/" || dstSub == "/" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	if srcTenant != dstTenant {
		log.Warn("refusing cross-tenant webdav move",
			"srcTenant", srcTenant,
			"dstTenant", dstTenant,
			"src", srcRaw,
			"dst", dstRaw,
		)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	if _, ok := mfs.tenants[srcTenant]; !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return true
	}
	return false
}

func handleMultiServerCopy(w http.ResponseWriter, r *http.Request, mfs *MultiFS, prefix string, log *slog.Logger) bool {
	hdr := r.Header.Get("Destination")
	if hdr == "" {
		return false
	}
	u, err := url.Parse(hdr)
	if err != nil {
		return false
	}
	if u.Host != "" && u.Host != r.Host {
		return false
	}

	srcRaw, okSrc := stripURLPrefix(r.URL.Path, prefix)
	dstRaw, okDst := stripURLPrefix(u.Path, prefix)
	if !okSrc || !okDst {
		return false
	}

	srcTenant, srcSub, srcIsRoot := splitTenantPath(srcRaw)
	dstTenant, dstSub, dstIsRoot := splitTenantPath(dstRaw)
	if srcIsRoot || dstIsRoot || srcSub == "/" || dstSub == "/" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}
	// 严禁跨租户 COPY，避免在后端未显式支持的情况下通过流式下载/上传意外跨越账号边界。
	if srcTenant != dstTenant {
		log.Warn("refusing cross-tenant webdav copy",
			"srcTenant", srcTenant,
			"dstTenant", dstTenant,
			"src", srcRaw,
			"dst", dstRaw,
		)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}

	tfs, ok := mfs.tenants[srcTenant]
	if !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return true
	}

	rawDepth := r.Header.Get("Depth")
	trimDepth := strings.TrimSpace(rawDepth)
	depth := strings.ToLower(trimDepth)
	if depth != "" && depth != "infinity" && depth != "0" {
		return false
	}

	srcRes := tfs.resolvePath(srcSub)
	dstRes := tfs.resolvePath(dstSub)
	if srcRes.kind != pathProvider || dstRes.kind != pathProvider {
		return false
	}
	if srcRes.remotePath == dstRes.remotePath {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	}

	ctx := r.Context()
	overwrite := r.Header.Get("Overwrite") != "F"
	_, statErr := tfs.statProvider(ctx, dstRes.remotePath)
	dstExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
		log.Error("webdav copy stat destination failed", "tenant", srcTenant, "dst", dstRes.remotePath, "err", statErr)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return true
	}
	if dstExists && !overwrite {
		http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
		return true
	}

	if err := tfs.prov.Copy(ctx, srcRes.remotePath, dstRes.remotePath); err != nil {
		if errors.Is(err, provider.ErrNotSupported) {
			// 当驱动不支持同租户服务端直拷时，记录日志并交由标准 WebDAV 流式复制处理。
			log.Info("provider copy unsupported, delegating to stream copy",
				"tenant", srcTenant,
				"src", srcRes.remotePath,
				"dst", dstRes.remotePath,
			)
			return false
		}
		if errors.Is(err, provider.ErrNotFound) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return true
		}
		if errors.Is(err, provider.ErrAlreadyExists) {
			http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
			return true
		}
		log.Error("webdav copy failed", "tenant", srcTenant, "src", srcRes.remotePath, "dst", dstRes.remotePath, "err", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return true
	}

	tfs.cache.Invalidate(dstRes.remotePath)
	if dstExists {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	w.WriteHeader(http.StatusCreated)
	return true
}

func isWebDAVWriteMethod(method string) bool {
	switch method {
	case http.MethodPut, http.MethodDelete, "MKCOL", "MOVE", "COPY", "PROPPATCH":
		return true
	default:
		return false
	}
}

func splitTenantPath(name string) (tenant string, sub string, isRoot bool) {
	p := cleanPOSIX(name)
	if p == "/" {
		return "", "", true
	}
	trimmed := strings.TrimPrefix(p, "/")
	t, rest, hasRest := strings.Cut(trimmed, "/")
	if !hasRest || rest == "" {
		return t, "/", false
	}
	return t, "/" + rest, false
}

func stripURLPrefix(rawPath string, prefix string) (string, bool) {
	if prefix == "" {
		return rawPath, true
	}
	if strings.HasPrefix(rawPath, prefix) {
		rest := strings.TrimPrefix(rawPath, prefix)
		if rest == "" || strings.HasPrefix(rest, "/") {
			return rest, true
		}
	}
	return "", false
}
