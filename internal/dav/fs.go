package dav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/webdav"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
)

// DirMount 描述单个同步目录在租户 WebDAV 虚拟命名空间下的挂载别名与远端路径映射。
type DirMount struct {
	Name       string
	RemotePath string
}

// Option 用于定制租户 WebDAV 文件系统的缓存与日志参数。
type Option func(*FS)

// WithCacheTTL 设置目录列表缓存过期时间；设为 0 可关闭缓存。
func WithCacheTTL(ttl time.Duration) Option {
	return func(f *FS) {
		f.cacheTTL = ttl
	}
}

// WithLogger 注入结构化日志记录器。
func WithLogger(log *slog.Logger) Option {
	return func(f *FS) {
		if log != nil {
			f.log = log
		}
	}
}

// WithClock 注入自定义时钟，便于单元测试缓存过期逻辑。
func WithClock(now func() time.Time) Option {
	return func(f *FS) {
		if now != nil {
			f.now = now
		}
	}
}

// WithReadCache 注入本地磁盘持久化读缓存，用于加速重复读取与 Finder 缩略图加载。
func WithReadCache(rc *ReadCache) Option {
	return func(f *FS) {
		f.readCache = rc
	}
}

// WithReadOnly 控制是否开启只读模式，拒绝所有 WebDAV 写入与删除操作。
func WithReadOnly(ro bool) Option {
	return func(f *FS) {
		f.readOnly = ro
	}
}

// WithIgnoreAppleJunk 控制是否短路拦截 macOS Finder/QuickLook 元数据探测文件。
func WithIgnoreAppleJunk(ignore bool) Option {
	return func(f *FS) {
		f.ignoreAppleJunk = ignore
	}
}

// FS 将单个租户的 StorageProvider 适配为 webdav.FileSystem，提供 /{hostname}/{dir-name}/... 虚拟路由与透传访问。
type FS struct {
	tenant          string
	prov            provider.StorageProvider
	hostname        string
	mounts          []DirMount
	byName          map[string]DirMount
	cacheTTL        time.Duration
	now             func() time.Time
	cache           *ListCache
	readCache       *ReadCache
	readOnly        bool
	ignoreAppleJunk bool
	log             *slog.Logger
	bootTime        time.Time
}

// NewTenantFS 为指定租户构建独立的 WebDAV 虚拟文件系统，严格隔离其存储后端、挂载别名与目录缓存。
func NewTenantFS(tenant string, prov provider.StorageProvider, hostname string, mounts []DirMount, opts ...Option) (*FS, error) {
	if err := config.ValidateTenantName(tenant); err != nil {
		return nil, fmt.Errorf("dav: invalid tenant %q: %w", tenant, err)
	}
	if prov == nil {
		return nil, fmt.Errorf("dav: tenant %q storage provider is required", tenant)
	}

	fs := &FS{
		tenant:          tenant,
		prov:            prov,
		hostname:        strings.TrimSpace(hostname),
		byName:          make(map[string]DirMount, len(mounts)),
		cacheTTL:        DefaultCacheTTL,
		now:             func() time.Time { return time.Now().UTC() },
		ignoreAppleJunk: true,
		log:             slog.Default(),
		bootTime:        time.Now().UTC(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(fs)
		}
	}
	// 为租户日志统一附加 tenant 维度，便于多账号并发排障。
	fs.log = fs.log.With("tenant", tenant)

	for _, m := range mounts {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			return nil, fmt.Errorf("dav: tenant %q mount has empty name", tenant)
		}
		if _, exists := fs.byName[name]; exists {
			return nil, fmt.Errorf("dav: duplicate mount name %q in tenant %q", name, tenant)
		}
		rawRemote := strings.TrimSpace(m.RemotePath)
		if rawRemote == "" {
			return nil, fmt.Errorf("dav: tenant %q mount %q has empty remote path", tenant, name)
		}
		norm := DirMount{
			Name:       name,
			RemotePath: cleanPOSIX(rawRemote),
		}
		fs.mounts = append(fs.mounts, norm)
		fs.byName[name] = norm
	}

	fs.cache = NewListCache(fs.cacheTTL, fs.now)
	return fs, nil
}

// Tenant 返回当前文件系统归属的租户标识。
func (f *FS) Tenant() string {
	if f == nil {
		return ""
	}
	return f.tenant
}

// ReadOnly 返回当前租户文件系统是否处于只读模式。
func (f *FS) ReadOnly() bool {
	if f == nil {
		return false
	}
	return f.readOnly
}

// InvalidateCache 供后台同步引擎在上传完成后主动失效对应远端路径缓存，确保 WebDAV 视图即时一致。
func (f *FS) InvalidateCache(remotePath string) {
	if f == nil || f.cache == nil {
		return
	}
	f.cache.Invalidate(remotePath)
}

type pathKind int

const (
	pathVirtualRoot pathKind = iota
	pathVirtualHost
	pathMountRoot
	pathProvider
	pathNotFound
)

type resolvedPath struct {
	kind       pathKind
	mount      DirMount
	remotePath string
}

func (f *FS) resolvePath(name string) resolvedPath {
	p := cleanPOSIX(name)
	if len(f.mounts) == 0 || f.hostname == "" {
		return resolvedPath{kind: pathProvider, remotePath: p}
	}
	if p == "/" {
		return resolvedPath{kind: pathVirtualRoot}
	}
	hostPrefix := "/" + f.hostname
	if p == hostPrefix {
		return resolvedPath{kind: pathVirtualHost}
	}
	if strings.HasPrefix(p, hostPrefix+"/") {
		rest := strings.TrimPrefix(p, hostPrefix+"/")
		dirName, sub, hasSub := strings.Cut(rest, "/")
		m, ok := f.byName[dirName]
		if !ok {
			// 隐藏底层网盘真实物理路径树，仅暴露已配置的挂载目录别名。
			return resolvedPath{kind: pathNotFound}
		}
		if !hasSub || sub == "" {
			return resolvedPath{kind: pathMountRoot, mount: m, remotePath: m.RemotePath}
		}
		return resolvedPath{
			kind:       pathProvider,
			mount:      m,
			remotePath: cleanPOSIX(m.RemotePath + "/" + sub),
		}
	}
	// 非虚拟主机前缀路径直接透传到底层存储，兼顾原生云盘路径直接访问。
	return resolvedPath{kind: pathProvider, remotePath: p}
}

// Mkdir 在远端创建目录并主动失效相关缓存；虚拟根路径不允许覆盖创建。
func (f *FS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	if f.readOnly || (f.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	res := f.resolvePath(name)
	switch res.kind {
	case pathVirtualRoot, pathVirtualHost:
		return os.ErrExist
	case pathNotFound:
		return os.ErrNotExist
	case pathMountRoot, pathProvider:
		if err := f.prov.Mkdir(ctx, res.remotePath); err != nil {
			return mapProviderErr(ctx, err)
		}
		f.cache.Invalidate(res.remotePath)
		return nil
	default:
		return os.ErrInvalid
	}
}

// RemoveAll 删除远端文件或目录并清理缓存；禁止通过 WebDAV 误删虚拟主机挂载树本身。
func (f *FS) RemoveAll(ctx context.Context, name string) error {
	if f.readOnly || (f.ignoreAppleJunk && isAppleJunkPath(name)) {
		return os.ErrPermission
	}
	res := f.resolvePath(name)
	switch res.kind {
	case pathVirtualRoot, pathVirtualHost, pathMountRoot:
		f.log.Warn("refusing to remove virtual mount root", "path", name)
		return os.ErrPermission
	case pathNotFound:
		return os.ErrNotExist
	case pathProvider:
		if err := f.prov.Remove(ctx, res.remotePath); err != nil {
			return mapProviderErr(ctx, err)
		}
		f.cache.Invalidate(res.remotePath)
		return nil
	default:
		return os.ErrInvalid
	}
}

// Rename 移动或重命名远端资源，并同时失效源、目标及其父目录缓存。
func (f *FS) Rename(ctx context.Context, oldName, newName string) error {
	if f.readOnly || (f.ignoreAppleJunk && (isAppleJunkPath(oldName) || isAppleJunkPath(newName))) {
		return os.ErrPermission
	}
	src := f.resolvePath(oldName)
	dst := f.resolvePath(newName)
	if src.kind == pathNotFound || dst.kind == pathNotFound {
		return os.ErrNotExist
	}
	if src.kind != pathProvider || dst.kind != pathProvider {
		return os.ErrPermission
	}
	if err := f.prov.Move(ctx, src.remotePath, dst.remotePath); err != nil {
		return mapProviderErr(ctx, err)
	}
	f.cache.InvalidateMove(src.remotePath, dst.remotePath)
	return nil
}

// Stat 查询文件或目录元信息，优先命中目录/单项短缓存以降低远端 API 频次。
func (f *FS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if f.ignoreAppleJunk && isAppleJunkPath(name) {
		return nil, os.ErrNotExist
	}
	res := f.resolvePath(name)
	switch res.kind {
	case pathVirtualRoot:
		return f.virtualDirInfo("/"), nil
	case pathVirtualHost:
		return f.virtualDirInfo(f.hostname), nil
	case pathNotFound:
		return nil, os.ErrNotExist
	case pathMountRoot:
		entry, err := f.statProvider(ctx, res.remotePath)
		if errors.Is(err, provider.ErrNotFound) {
			// 已配置但尚未首次同步的挂载根目录视为可见空目录，避免挂载浏览报错。
			return f.virtualDirInfo(res.mount.Name), nil
		}
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		cp := *entry
		cp.Name = res.mount.Name
		return &davFileInfo{entry: cp}, nil
	case pathProvider:
		entry, err := f.statProvider(ctx, res.remotePath)
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		return &davFileInfo{entry: *entry}, nil
	default:
		return nil, os.ErrInvalid
	}
}

// OpenFile 按读写模式打开远端文件或目录：只读文件采用按需懒打开支持 Range Seek；写入先落盘临时文件以获取精确大小。
func (f *FS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0
	if isWrite && f.readOnly {
		return nil, os.ErrPermission
	}
	if f.ignoreAppleJunk && isAppleJunkPath(name) {
		if isWrite {
			return nil, os.ErrPermission
		}
		return nil, os.ErrNotExist
	}
	res := f.resolvePath(name)

	if isWrite {
		return f.openWriteFile(ctx, res)
	}
	return f.openReadFile(ctx, res)
}

func (f *FS) openWriteFile(ctx context.Context, res resolvedPath) (webdav.File, error) {
	if res.kind == pathNotFound {
		return nil, os.ErrNotExist
	}
	if res.kind != pathProvider {
		return nil, os.ErrPermission
	}

	parent := path.Dir(res.remotePath)
	if res.mount.RemotePath != "" && parent == res.mount.RemotePath {
		if err := f.prov.Mkdir(ctx, res.mount.RemotePath); err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		f.cache.Invalidate(res.mount.RemotePath)
	} else if parent != "/" {
		pEntry, err := f.statProvider(ctx, parent)
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		if !pEntry.IsDir {
			return nil, os.ErrNotExist
		}
	}

	tmp, err := os.CreateTemp("", "omni-dav-put-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("dav: create put temp file: %w", err)
	}
	return &davWriteFile{
		ctx:        ctx,
		fs:         f,
		remotePath: res.remotePath,
		name:       path.Base(res.remotePath),
		tmp:        tmp,
	}, nil
}

func (f *FS) openReadFile(ctx context.Context, res resolvedPath) (webdav.File, error) {
	switch res.kind {
	case pathVirtualRoot:
		remoteEntries, err := f.listOptionalProvider(ctx, "/")
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		primary := []os.FileInfo{f.virtualDirInfo(f.hostname)}
		children := mergeDirInfos(primary, remoteEntries)
		return newVirtualDirFile(f.virtualDirInfo("/"), children), nil
	case pathVirtualHost:
		primary := make([]os.FileInfo, 0, len(f.mounts))
		for _, m := range f.mounts {
			primary = append(primary, f.virtualDirInfo(m.Name))
		}
		// 仅返回并排序当前主机已配置的挂载别名，不枚举云端 /{hostname} 下的真实物理目录（如 home）。
		children := mergeDirInfos(primary, nil)
		return newVirtualDirFile(f.virtualDirInfo(f.hostname), children), nil
	case pathNotFound:
		return nil, os.ErrNotExist
	case pathMountRoot:
		entry, err := f.statProvider(ctx, res.remotePath)
		if errors.Is(err, provider.ErrNotFound) {
			return newVirtualDirFile(f.virtualDirInfo(res.mount.Name), nil), nil
		}
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		cp := *entry
		cp.Name = res.mount.Name
		if !cp.IsDir {
			return nil, os.ErrInvalid
		}
		return &davReadFile{ctx: ctx, fs: f, entry: cp, remotePath: res.remotePath}, nil
	case pathProvider:
		entry, err := f.statProvider(ctx, res.remotePath)
		if err != nil {
			return nil, mapProviderErr(ctx, err)
		}
		return &davReadFile{ctx: ctx, fs: f, entry: *entry, remotePath: res.remotePath}, nil
	default:
		return nil, os.ErrInvalid
	}
}

func (f *FS) statProvider(ctx context.Context, remotePath string) (*provider.Entry, error) {
	if cached, found, missing := f.cache.LookupStat(remotePath); found {
		return cached, nil
	} else if missing {
		return nil, provider.ErrNotFound
	}
	entry, err := f.prov.Stat(ctx, remotePath)
	if err != nil {
		return nil, err
	}
	f.cache.SetStat(remotePath, entry)
	return entry, nil
}

// listOptionalProvider 列举可选的云端上级目录，仅忽略 ErrNotFound，真实网络/鉴权异常必须显式返回。
func (f *FS) listOptionalProvider(ctx context.Context, remoteDir string) ([]provider.Entry, error) {
	entries, err := f.listProvider(ctx, remoteDir)
	if errors.Is(err, provider.ErrNotFound) {
		return nil, nil
	}
	return entries, err
}

// mergeDirInfos 合并虚拟挂载别名与云端真实目录项，按名称去重（primary 优先）并稳定排序。
func mergeDirInfos(primary []os.FileInfo, remote []provider.Entry) []os.FileInfo {
	seen := make(map[string]struct{}, len(primary)+len(remote))
	out := make([]os.FileInfo, 0, len(primary)+len(remote))
	for _, fi := range primary {
		name := fi.Name()
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, fi)
	}
	for _, e := range remote {
		if e.Name == "" {
			continue
		}
		if _, dup := seen[e.Name]; dup {
			continue
		}
		seen[e.Name] = struct{}{}
		out = append(out, &davFileInfo{entry: e})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Name() < out[j].Name()
	})
	return out
}

func (f *FS) listProvider(ctx context.Context, remoteDir string) ([]provider.Entry, error) {
	if cached, ok := f.cache.GetList(remoteDir); ok {
		return cached, nil
	}
	entries, err := f.prov.List(ctx, remoteDir)
	if err != nil {
		return nil, err
	}
	f.cache.SetList(remoteDir, entries)
	return entries, nil
}

func (f *FS) virtualDirInfo(name string) os.FileInfo {
	return &davFileInfo{
		entry: provider.Entry{
			Name:    name,
			IsDir:   true,
			ModTime: f.bootTime,
		},
	}
}

// mapProviderErr 将存储驱动错误映射为 os 标准错误，并同步向请求上下文登记后端不可用异常以便 HTTP 层返回 503。
func mapProviderErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrUnavailable) {
		recordUnavailable(ctx, err)
		return err
	}
	if errors.Is(err, provider.ErrNotFound) {
		return os.ErrNotExist
	}
	if errors.Is(err, provider.ErrAlreadyExists) {
		return os.ErrExist
	}
	return err
}

type davFileInfo struct {
	entry provider.Entry
}

func (fi *davFileInfo) Name() string { return fi.entry.Name }
func (fi *davFileInfo) Size() int64  { return fi.entry.Size }
func (fi *davFileInfo) Mode() os.FileMode {
	if fi.entry.IsDir {
		return os.ModeDir | 0o755
	}
	return 0o644
}
func (fi *davFileInfo) ModTime() time.Time { return fi.entry.ModTime }
func (fi *davFileInfo) IsDir() bool        { return fi.entry.IsDir }
func (fi *davFileInfo) Sys() any           { return nil }

// ContentType 避免 x/net/webdav 在 PROPFIND 时为了嗅探未知扩展名而打开远端下载流触发风控。
func (fi *davFileInfo) ContentType(context.Context) (string, error) {
	if fi.entry.IsDir {
		return "httpd/unix-directory", nil
	}
	if ct := mime.TypeByExtension(filepath.Ext(fi.entry.Name)); ct != "" {
		return ct, nil
	}
	return "application/octet-stream", nil
}

// ETag 向 WebDAV 客户端提供稳定资源指纹以支持条件请求与缓存校验。
func (fi *davFileInfo) ETag(context.Context) (string, error) {
	if fi.entry.ETag != "" {
		trimmed := strings.Trim(fi.entry.ETag, `"`)
		return fmt.Sprintf(`"%s"`, trimmed), nil
	}
	return fmt.Sprintf(`"%x%x"`, fi.entry.ModTime.UnixNano(), fi.entry.Size), nil
}

type virtualDirFile struct {
	info     os.FileInfo
	children []os.FileInfo
	pos      int
}

func newVirtualDirFile(info os.FileInfo, children []os.FileInfo) *virtualDirFile {
	return &virtualDirFile{info: info, children: children}
}

func (d *virtualDirFile) Read([]byte) (int, error)       { return 0, os.ErrInvalid }
func (d *virtualDirFile) Write([]byte) (int, error)      { return 0, os.ErrPermission }
func (d *virtualDirFile) Seek(int64, int) (int64, error) { return 0, os.ErrInvalid }
func (d *virtualDirFile) Close() error                   { return nil }
func (d *virtualDirFile) Stat() (os.FileInfo, error)     { return d.info, nil }
func (d *virtualDirFile) Readdir(count int) ([]os.FileInfo, error) {
	return sliceDirInfos(d.children, &d.pos, count)
}

type davReadFile struct {
	ctx        context.Context
	fs         *FS
	entry      provider.Entry
	remotePath string

	localFile *os.File
	reader    io.ReadCloser
	offset    int64
	streamAt  int64
	dirInfos  []os.FileInfo
	dirLoaded bool
	dirPos    int
}

func (f *davReadFile) Stat() (os.FileInfo, error) {
	return &davFileInfo{entry: f.entry}, nil
}

func (f *davReadFile) Write([]byte) (int, error) {
	return 0, os.ErrPermission
}

func (f *davReadFile) Readdir(count int) ([]os.FileInfo, error) {
	if !f.entry.IsDir {
		return nil, os.ErrInvalid
	}
	if !f.dirLoaded {
		entries, err := f.fs.listProvider(f.ctx, f.remotePath)
		if err != nil {
			if errors.Is(err, provider.ErrNotFound) {
				// 当云端目录尚未实际建目录但 Stat 已将其视为空目录（如未初始化的根目录）时，
				// 返回空切片而非 ErrNotExist，避免 x/net/webdav 写出 207 头后再触发 superfluous WriteHeader。
				if f.fs != nil && f.fs.log != nil {
					f.fs.log.Debug("webdav readdir target not found on remote, treating as empty dir", "path", f.remotePath)
				}
				f.dirInfos = []os.FileInfo{}
				f.dirLoaded = true
				return sliceDirInfos(f.dirInfos, &f.dirPos, count)
			}
			return nil, mapProviderErr(f.ctx, err)
		}
		infos := make([]os.FileInfo, 0, len(entries))
		for _, e := range entries {
			infos = append(infos, &davFileInfo{entry: e})
		}
		f.dirInfos = infos
		f.dirLoaded = true
	}
	return sliceDirInfos(f.dirInfos, &f.dirPos, count)
}

func (f *davReadFile) Seek(offset int64, whence int) (int64, error) {
	if f.entry.IsDir {
		return 0, os.ErrInvalid
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.offset + offset
	case io.SeekEnd:
		next = f.entry.Size + offset
	default:
		return 0, os.ErrInvalid
	}
	if next < 0 {
		return 0, os.ErrInvalid
	}
	if f.localFile != nil {
		if _, err := f.localFile.Seek(next, io.SeekStart); err != nil {
			return 0, err
		}
		f.offset = next
		return next, nil
	}
	if f.reader != nil && next != f.streamAt {
		_ = f.reader.Close()
		f.reader = nil
	}
	f.offset = next
	return next, nil
}

func (f *davReadFile) Read(p []byte) (int, error) {
	if f.entry.IsDir {
		return 0, os.ErrInvalid
	}
	if f.offset >= f.entry.Size {
		return 0, io.EOF
	}
	if f.localFile == nil && f.reader == nil && f.fs.readCache != nil {
		lf, cached, err := f.fs.readCache.Open(f.ctx, f.fs.tenant, f.remotePath, f.entry, func(c context.Context) (io.ReadCloser, error) {
			rc, _, openErr := f.fs.prov.Open(c, f.remotePath, 0, -1)
			return rc, openErr
		})
		if err != nil {
			return 0, mapProviderErr(f.ctx, err)
		}
		if cached && lf != nil {
			if f.offset > 0 {
				if _, seekErr := lf.Seek(f.offset, io.SeekStart); seekErr != nil {
					_ = lf.Close()
					return 0, seekErr
				}
			}
			f.localFile = lf
		}
	}
	if f.localFile != nil {
		n, err := f.localFile.Read(p)
		f.offset += int64(n)
		return n, err
	}
	// 延迟到实际读取字节时再打开远端流，使 HEAD 与 Range 请求能够直达目标偏移。
	if f.reader == nil {
		rc, _, err := f.fs.prov.Open(f.ctx, f.remotePath, f.offset, -1)
		if err != nil {
			return 0, mapProviderErr(f.ctx, err)
		}
		f.reader = rc
		f.streamAt = f.offset
	}
	n, err := f.reader.Read(p)
	f.offset += int64(n)
	f.streamAt += int64(n)
	return n, err
}

func (f *davReadFile) Close() error {
	var errs []error
	if f.localFile != nil {
		if err := f.localFile.Close(); err != nil {
			errs = append(errs, err)
		}
		f.localFile = nil
	}
	if f.reader != nil {
		if err := f.reader.Close(); err != nil {
			errs = append(errs, err)
		}
		f.reader = nil
	}
	return errors.Join(errs...)
}

type davWriteFile struct {
	ctx        context.Context
	fs         *FS
	remotePath string
	name       string
	tmp        *os.File
	closed     bool
}

func (f *davWriteFile) Read([]byte) (int, error)           { return 0, os.ErrInvalid }
func (f *davWriteFile) Seek(int64, int) (int64, error)     { return 0, os.ErrInvalid }
func (f *davWriteFile) Readdir(int) ([]os.FileInfo, error) { return nil, os.ErrInvalid }

func (f *davWriteFile) Write(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	return f.tmp.Write(p)
}

func (f *davWriteFile) Stat() (os.FileInfo, error) {
	info, err := f.tmp.Stat()
	if err != nil {
		return nil, err
	}
	return &davFileInfo{
		entry: provider.Entry{
			Name:    f.name,
			Path:    f.remotePath,
			Size:    info.Size(),
			ModTime: info.ModTime(),
		},
	}, nil
}

func (f *davWriteFile) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true
	tmpPath := f.tmp.Name()
	defer func() {
		_ = f.tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	info, err := f.tmp.Stat()
	if err != nil {
		return fmt.Errorf("dav: stat upload temp file: %w", err)
	}
	if _, err := f.tmp.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("dav: rewind upload temp file: %w", err)
	}

	if _, err := f.fs.prov.Put(f.ctx, f.remotePath, f.tmp, info.Size(), info.ModTime()); err != nil {
		f.fs.log.Error("webdav put upload failed", "path", f.remotePath, "err", err)
		return mapProviderErr(f.ctx, err)
	}
	f.fs.cache.Invalidate(f.remotePath)
	return nil
}

func sliceDirInfos(all []os.FileInfo, pos *int, count int) ([]os.FileInfo, error) {
	if count <= 0 {
		out := all[*pos:]
		*pos = len(all)
		return out, nil
	}
	if *pos >= len(all) {
		return nil, io.EOF
	}
	end := *pos + count
	if end > len(all) {
		end = len(all)
	}
	out := all[*pos:end]
	*pos = end
	return out, nil
}
