package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/cryptox"
	"omni-dav/internal/plugin"
	"omni-dav/internal/provider"
)

const defaultQueueSize = 256

// Options 配置同步引擎的队列容量、日志器与上传完成后的跨租户缓存失效回调。
type Options struct {
	QueueSize  int
	Logger     *slog.Logger
	OnUploaded func(tenant, remotePath string)
}

// Summary 汇总单次或单轮同步执行的文件处理计数与变更详情。
type Summary struct {
	Uploaded         int
	SkippedUnchanged int
	SkippedEmpty     int
	DryRun           bool
	Results          []UploadResult
}

// UploadResult 描述单个同步项（文件或目录归档）的执行结果及其所属租户。
type UploadResult struct {
	Tenant     string
	DirName    string
	LocalPath  string
	RemotePath string
	Size       int64
	Action     string
}

// CheckStatus 表示本地与远端比对后的差异状态。
type CheckStatus string

const (
	StatusSynced       CheckStatus = "synced"
	StatusMissing      CheckStatus = "missing"
	StatusModified     CheckStatus = "modified"
	StatusEmptySkipped CheckStatus = "empty_skipped"
	StatusRemoteOnly   CheckStatus = "remote_only"
)

// CheckItem 描述单条本地或远端文件在 check 中的对齐状态及其所属租户。
type CheckItem struct {
	Tenant     string
	DirName    string
	RelPath    string
	LocalPath  string
	RemotePath string
	LocalSize  int64
	RemoteSize int64
	Status     CheckStatus
}

// LocalFileInfo 描述扫描到的本地有效待同步文件信息。
type LocalFileInfo struct {
	RelPath    string
	LocalPath  string
	RemotePath string
	Size       int64
	ModTime    time.Time
}

// DirListing 汇总单个配置目录的本地与远端文件视图，供 ls 命令按租户展示。
type DirListing struct {
	Tenant      string
	DirName     string
	LocalRoot   string
	RemoteRoot  string
	Plugins     []string
	LocalFiles  []LocalFileInfo
	RemoteFiles []provider.Entry
}

type dirTarget struct {
	cfg         config.DirConfig
	tenant      string
	prov        provider.StorageProvider
	name        string
	localPath   string
	remoteRoot  string
	skipHidden  bool
	watch       bool
	interval    time.Duration
	debounce    time.Duration
	pluginsHash string
	filePlugin  *plugin.EncPlugin
	archPlugin  *plugin.ArchiveEncPlugin
	isArchive   bool
	excludes    []excludeRule
}

// Syncer 负责多租户多目录增量推送、内置/自定义排除过滤、插件流水线转换以及 fsnotify 实时监听防抖同步。
type Syncer struct {
	cfg           *config.Config
	providers     map[string]provider.StorageProvider
	state         *StateStore
	targets       []*dirTarget
	log           *slog.Logger
	queueSize     int
	onUploaded    func(tenant, remotePath string)
	prog          *progressTracker
	queuedJobs    atomic.Int64
	overflowCount atomic.Int64
}

// New 根据全局配置与按租户映射的存储后端初始化同步引擎；
// 若任一配置目录指向缺失或空 provider 的租户、或包含非法插件/排除规则，均在构造期显式失败，不做静默回退。
func New(cfg *config.Config, providers map[string]provider.StorageProvider, state *StateStore, opts Options) (*Syncer, error) {
	if cfg == nil {
		return nil, errors.New("syncer: config is required")
	}
	if len(providers) == 0 {
		return nil, errors.New("syncer: storage providers are required")
	}
	if state == nil {
		return nil, errors.New("syncer: state store is required")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	qSize := opts.QueueSize
	if qSize <= 0 {
		qSize = defaultQueueSize
	}

	// 复制 provider 映射表，防止外部在构造后并发修改 map 破坏租户路由隔离。
	provMap := make(map[string]provider.StorageProvider, len(providers))
	for k, v := range providers {
		provMap[k] = v
	}

	targets := make([]*dirTarget, 0, len(cfg.Dirs))
	for _, d := range cfg.Dirs {
		tenant := strings.TrimSpace(d.Tenant)
		if tenant == "" {
			return nil, fmt.Errorf("syncer: dir %q has empty tenant", d.EffectiveName())
		}
		prov, ok := provMap[tenant]
		if !ok || prov == nil {
			return nil, fmt.Errorf("syncer: dir %q references missing provider for tenant %q", d.EffectiveName(), tenant)
		}
		t, err := buildDirTarget(cfg, d, tenant, prov, logger)
		if err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}

	now := time.Now().UTC()
	return &Syncer{
		cfg:        cfg,
		providers:  provMap,
		state:      state,
		targets:    targets,
		log:        logger,
		queueSize:  qSize,
		onUploaded: opts.OnUploaded,
		prog:       newProgressTracker(targets, now),
	}, nil
}

func buildDirTarget(
	cfg *config.Config,
	d config.DirConfig,
	tenant string,
	prov provider.StorageProvider,
	logger *slog.Logger,
) (*dirTarget, error) {
	interval, err := d.IntervalDuration()
	if err != nil {
		return nil, fmt.Errorf("syncer: dir %q: %w", d.EffectiveName(), err)
	}
	debounce, err := d.DebounceDuration()
	if err != nil {
		return nil, fmt.Errorf("syncer: dir %q: %w", d.EffectiveName(), err)
	}
	rules, err := compileExcludeRules(d.Excludes)
	if err != nil {
		return nil, fmt.Errorf("syncer: dir %q: %w", d.EffectiveName(), err)
	}

	t := &dirTarget{
		cfg:         d,
		tenant:      tenant,
		prov:        prov,
		name:        d.EffectiveName(),
		localPath:   filepath.Clean(d.LocalPath),
		remoteRoot:  cfg.ResolveDirRemotePath(d),
		skipHidden:  d.EffectiveSkipHidden(),
		watch:       d.EffectiveWatch(),
		interval:    interval,
		debounce:    debounce,
		pluginsHash: ComputePluginsHash(d.Plugins, cfg.Encryption.Key),
		excludes:    rules,
	}

	encOpts := plugin.EncOptions{
		Logger: logger,
		ShouldExclude: func(rel string, isDir bool) bool {
			return t.isExcluded(rel, isDir)
		},
	}
	if key, err := cryptox.ParseKey(cfg.Encryption.Key); err == nil {
		encOpts.Key = key
	}
	plugins, err := plugin.BuildPlugins(d.Plugins, encOpts)
	if err != nil {
		return nil, fmt.Errorf("syncer: dir %q plugins: %w", t.name, err)
	}
	for _, p := range plugins {
		switch typed := p.(type) {
		case *plugin.EncPlugin:
			t.filePlugin = typed
		case *plugin.ArchiveEncPlugin:
			t.archPlugin = typed
			t.isArchive = true
		}
	}
	return t, nil
}

// Push 手动执行一次指定租户/目录（或全部配置目录）的增量 copy 推送，支持 dryRun 演练。
func (s *Syncer) Push(ctx context.Context, tenantFilter, selector string, dryRun bool) (*Summary, error) {
	selected, err := s.resolveSelector(tenantFilter, selector)
	if err != nil {
		return nil, err
	}
	summary := &Summary{DryRun: dryRun}
	for _, sel := range selected {
		if err := s.syncSelection(ctx, sel.target, sel.subRel, dryRun, summary); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

// Run 启动后台多目录监听与定期巡检同步，直至 ctx 取消。
// 先启动 worker、fsnotify 监听与定时巡检，再异步投递初始全量扫描任务，避免大目录同步阻塞 WebDAV 启动或因瞬时网络报错退出。
// 若启动阶段的目录检查或 fsnotify 注册失败，仍显式返回错误阻止带病运行。
func (s *Syncer) Run(ctx context.Context) error {
	s.prog.setStartedAt(time.Now().UTC())
	if len(s.targets) == 0 {
		s.log.Info("syncer started with zero configured directories")
		<-ctx.Done()
		return nil
	}

	for _, t := range s.targets {
		info, err := os.Stat(t.localPath)
		if err != nil {
			s.log.Error("configured sync directory unavailable", "tenant", t.tenant, "dir", t.name, "path", t.localPath, "err", err)
			return fmt.Errorf("syncer: stat dir %s: %w", t.localPath, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("syncer: configured path %s is not a directory", t.localPath)
		}
	}

	if err := s.refreshAllBaselines(ctx); err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	s.queuedJobs.Store(0)
	s.overflowCount.Store(0)
	defer func() {
		s.queuedJobs.Store(0)
		s.overflowCount.Store(0)
	}()

	jobs := make(chan syncJob, s.queueSize)
	overflow := make([]bool, len(s.targets))
	overflowNotify := make(chan struct{}, 1)
	var ovMu sync.Mutex
	countOverflowLocked := func() int64 {
		var cnt int64
		for _, flag := range overflow {
			if flag {
				cnt++
			}
		}
		return cnt
	}
	markOverflow := func(idx int) {
		ovMu.Lock()
		overflow[idx] = true
		s.overflowCount.Store(countOverflowLocked())
		ovMu.Unlock()
		// 非阻塞唤醒 worker 消化溢出标记，确保即使队列满也不会遗漏初始或增量补扫。
		select {
		case overflowNotify <- struct{}{}:
		default:
		}
	}
	takeOverflow := func(idx int) bool {
		ovMu.Lock()
		v := overflow[idx]
		overflow[idx] = false
		s.overflowCount.Store(countOverflowLocked())
		ovMu.Unlock()
		return v
	}

	runFullDir := func(t *dirTarget) {
		sum := &Summary{}
		if err := s.syncSelection(runCtx, t, "", false, sum); err != nil {
			if !errors.Is(err, context.Canceled) && runCtx.Err() == nil {
				s.log.Error("background dir sync failed", "tenant", t.tenant, "dir", t.name, "uploaded", sum.Uploaded, "err", err)
			}
			return
		}
		if sum.Uploaded > 0 {
			s.log.Info("background dir sync finished",
				"tenant", t.tenant,
				"dir", t.name,
				"uploaded", sum.Uploaded,
				"skipped_unchanged", sum.SkippedUnchanged,
				"skipped_empty", sum.SkippedEmpty,
			)
		}
	}

	// 单工作协程顺序消费有界队列，避免同一文件并发加密或状态文件竞争。
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for {
			select {
			case <-runCtx.Done():
				return
			case job := <-jobs:
				s.queuedJobs.Add(-1)
				t := s.targets[job.dirIdx]
				if job.fullDir || takeOverflow(job.dirIdx) {
					runFullDir(t)
					continue
				}
				if err := s.syncJobPath(runCtx, t, job.path); err != nil && !errors.Is(err, context.Canceled) && runCtx.Err() == nil {
					s.log.Error("background path sync failed", "tenant", t.tenant, "dir", t.name, "path", job.path, "err", err)
				}
			case <-overflowNotify:
				for idx, t := range s.targets {
					if runCtx.Err() != nil {
						return
					}
					if takeOverflow(idx) {
						runFullDir(t)
					}
				}
			}
		}
	}()

	var wg sync.WaitGroup
	var watchers []io.Closer
	for idx, t := range s.targets {
		if t.watch {
			w, err := s.startWatcher(runCtx, idx, t, jobs, &s.queuedJobs, markOverflow, &wg)
			if err != nil {
				cancelRun()
				for _, opened := range watchers {
					_ = opened.Close()
				}
				wg.Wait()
				<-workerDone
				return err
			}
			watchers = append(watchers, w)
		}
		s.startTicker(runCtx, idx, t, jobs, &s.queuedJobs, markOverflow, &wg)
	}

	// 在 worker、watcher 与 ticker 就绪后异步投递初始全量扫描任务，避免超大目录首轮上传卡死网关启动。
	for idx, t := range s.targets {
		job := syncJob{dirIdx: idx, fullDir: true}
		enqueueJob(runCtx, jobs, job, &s.queuedJobs, markOverflow, s.log, t.name)
	}
	s.log.Info("initial sync jobs queued", "dirs", len(s.targets))

	<-ctx.Done()
	cancelRun()
	for _, w := range watchers {
		_ = w.Close()
	}
	wg.Wait()
	<-workerDone
	return nil
}

type selectedTarget struct {
	target *dirTarget
	subRel string
}

// resolveSelector 按可选租户过滤与目录选择器（支持 <tenant>/<dir>、裸目录名或绝对路径）定位目标目录；
// 当不同租户存在同名目录且未指定租户时显式返回歧义错误，禁止静默猜测。
func (s *Syncer) resolveSelector(tenantFilter, selector string) ([]selectedTarget, error) {
	tenant := strings.TrimSpace(tenantFilter)
	candidates := s.targets
	if tenant != "" {
		if !s.hasTenant(tenant) {
			return nil, fmt.Errorf("syncer: unknown tenant %q", tenant)
		}
		filtered := make([]*dirTarget, 0, len(s.targets))
		for _, t := range s.targets {
			if t.tenant == tenant {
				filtered = append(filtered, t)
			}
		}
		candidates = filtered
	}

	trimmed := strings.TrimSpace(selector)
	if trimmed == "" {
		out := make([]selectedTarget, 0, len(candidates))
		for _, t := range candidates {
			out = append(out, selectedTarget{target: t})
		}
		return out, nil
	}

	cleanAbs := ""
	if filepath.IsAbs(trimmed) {
		cleanAbs = filepath.Clean(trimmed)
	}
	slashRaw := filepath.ToSlash(trimmed)
	slashSel := strings.TrimSuffix(slashRaw, "/")

	// 1. 优先匹配本地绝对路径（全局唯一）。
	if cleanAbs != "" {
		for _, t := range candidates {
			if cleanAbs == t.localPath {
				return []selectedTarget{{target: t}}, nil
			}
			if strings.HasPrefix(cleanAbs, t.localPath+string(filepath.Separator)) {
				rel, err := filepath.Rel(t.localPath, cleanAbs)
				if err != nil {
					return nil, err
				}
				return []selectedTarget{{target: t, subRel: filepath.ToSlash(rel)}}, nil
			}
		}
	}

	// 2. 匹配显式带租户前缀的 <tenant>/<dir> 或 <tenant>/<dir>/<subRel>（同租户内唯一）。
	for _, t := range candidates {
		qual := t.tenant + "/" + t.name
		if slashSel == qual {
			return []selectedTarget{{target: t}}, nil
		}
		if strings.HasPrefix(slashSel, qual+"/") {
			sub := strings.TrimPrefix(slashSel, qual+"/")
			return []selectedTarget{{target: t, subRel: sub}}, nil
		}
	}

	// 3. 匹配裸目录名 <dir> 或 <dir>/<subRel>；跨租户重名时必须显式报错。
	var matches []selectedTarget
	for _, t := range candidates {
		if trimmed == t.name {
			matches = append(matches, selectedTarget{target: t})
			continue
		}
		if strings.HasPrefix(slashSel, t.name+"/") {
			sub := strings.TrimPrefix(slashSel, t.name+"/")
			matches = append(matches, selectedTarget{target: t, subRel: sub})
		}
	}
	if len(matches) == 1 {
		return matches, nil
	}
	if len(matches) > 1 {
		tenants := make([]string, 0, len(matches))
		for _, m := range matches {
			tenants = append(tenants, m.target.tenant)
		}
		sort.Strings(tenants)
		return nil, fmt.Errorf(
			"syncer: selector %q is ambiguous across tenants [%s]; specify --tenant or use <tenant>/<dir>",
			selector, strings.Join(tenants, ", "),
		)
	}

	if tenant != "" {
		return nil, fmt.Errorf("syncer: directory %q not found in tenant %q", selector, tenant)
	}
	return nil, fmt.Errorf("syncer: directory %q not found in config dirs", selector)
}

func (s *Syncer) hasTenant(tenant string) bool {
	if len(s.cfg.Tenants) > 0 {
		_, ok := s.cfg.Tenants[tenant]
		return ok
	}
	_, ok := s.providers[tenant]
	return ok
}

func (t *dirTarget) remoteFilePath(rel string) string {
	remoteRel := rel
	if t.filePlugin != nil {
		remoteRel = t.filePlugin.RemoteName(rel)
	}
	return path.Join(t.remoteRoot, remoteRel)
}

func (s *Syncer) syncSelection(ctx context.Context, t *dirTarget, subRel string, dryRun bool, summary *Summary) (retErr error) {
	if !dryRun {
		defer func() {
			s.prog.finishDirScan(t, retErr)
		}()
	}

	targetPath := t.localPath
	if subRel != "" {
		subOS := filepath.FromSlash(subRel)
		targetPath = filepath.Join(t.localPath, subOS)
	}
	info, err := os.Lstat(targetPath)
	if err != nil {
		return fmt.Errorf("syncer: lstat %s: %w", targetPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		s.log.Debug("skipping symlink target", "path", targetPath)
		return nil
	}

	if !dryRun && subRel == "" && info.IsDir() {
		s.prog.beginDirScan(t)
		if snap, snapErr := s.collectProgressSnapshot(ctx, t); snapErr == nil {
			s.prog.applySnapshot(t, snap)
		}
	}

	if t.isArchive {
		if !info.IsDir() {
			return fmt.Errorf("syncer: archive+enc requires directory path, got file %s", targetPath)
		}
		return s.syncArchiveDir(ctx, t, targetPath, subRel, dryRun, summary)
	}

	remoteCache := make(map[string]map[string]provider.Entry)
	ensuredDirs := make(map[string]bool)

	if !info.IsDir() {
		rel := subRel
		if t.isExcluded(rel, false) {
			return nil
		}
		if info.Size() == 0 {
			s.log.Warn("skipping 0-byte file due to provider constraint", "dir", t.name, "path", targetPath)
			summary.SkippedEmpty++
			return nil
		}
		if err := s.syncRegularFile(ctx, t, targetPath, rel, info, remoteCache, ensuredDirs, dryRun, summary); err != nil {
			if !dryRun && !errors.Is(err, context.Canceled) {
				s.prog.recordFileError(t, err)
			}
			return err
		}
		return nil
	}

	var firstErr error
	walkErr := filepath.WalkDir(targetPath, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if cur == targetPath || d == nil {
				return walkErr
			}
			// 局部子目录遍历失败时记录错误并跳过该分支，保证同目录下其他健康目录仍可完成同步。
			s.log.Error("walk directory entry failed", "dir", t.name, "path", cur, "err", walkErr)
			if !dryRun {
				s.prog.recordFileError(t, walkErr)
			}
			if firstErr == nil {
				firstErr = walkErr
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		relOS, err := filepath.Rel(t.localPath, cur)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if rel != "." && t.isExcluded(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}

		fInfo, err := d.Info()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Error("stat directory entry failed", "dir", t.name, "rel", rel, "err", err)
			if !dryRun {
				s.prog.recordFileError(t, err)
			}
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		if !fInfo.Mode().IsRegular() {
			return nil
		}
		if fInfo.Size() == 0 {
			s.log.Warn("skipping 0-byte file due to provider constraint", "dir", t.name, "path", cur)
			summary.SkippedEmpty++
			return nil
		}
		if syncErr := s.syncRegularFile(ctx, t, cur, rel, fInfo, remoteCache, ensuredDirs, dryRun, summary); syncErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// 单文件失败时先打错误日志并记录首个错误，再继续同步后续文件，防止单点故障阻断大目录整体进度。
			s.log.Error("sync regular file failed", "dir", t.name, "rel", rel, "err", syncErr)
			if !dryRun {
				s.prog.recordFileError(t, syncErr)
			}
			if firstErr == nil {
				firstErr = syncErr
			}
			return nil
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	return firstErr
}

func (s *Syncer) syncRegularFile(
	ctx context.Context,
	t *dirTarget,
	localFile string,
	rel string,
	info os.FileInfo,
	remoteCache map[string]map[string]provider.Entry,
	ensuredDirs map[string]bool,
	dryRun bool,
	summary *Summary,
) error {
	remoteFile := t.remoteFilePath(rel)
	mtimeNano := info.ModTime().UnixNano()

	if rec, ok := s.state.Get(localFile); ok {
		if rec.Size == info.Size() && rec.MtimeUnixNano == mtimeNano && rec.RemotePath == remoteFile && rec.PluginsHash == t.pluginsHash {
			if !dryRun {
				s.prog.markFileSynced(t, localFile, info.Size())
			}
			summary.SkippedUnchanged++
			return nil
		}
	} else if t.filePlugin == nil {
		// 仅在缺失本地 state.json 且未启用变更大小插件时，比对远端已有同大小同时间戳文件以避免重复传输。
		remoteDir := path.Dir(remoteFile)
		dirMap, err := s.cachedRemoteDir(ctx, t, remoteDir, remoteCache)
		if err != nil {
			return err
		}
		baseName := path.Base(remoteFile)
		if entry, exists := dirMap[baseName]; exists && !entry.IsDir {
			if entry.Size == info.Size() && entry.ModTime.Unix() >= info.ModTime().Unix() {
				if !dryRun {
					if err := s.state.Set(FileRecord{
						LocalPath:     localFile,
						Size:          info.Size(),
						MtimeUnixNano: mtimeNano,
						RemotePath:    remoteFile,
						PluginsHash:   t.pluginsHash,
						UpdatedAt:     time.Now().UTC().Unix(),
					}); err != nil {
						return err
					}
					s.prog.markFileSynced(t, localFile, info.Size())
				}
				summary.SkippedUnchanged++
				return nil
			}
		}
	}

	if dryRun {
		summary.Uploaded++
		summary.Results = append(summary.Results, UploadResult{
			Tenant:     t.tenant,
			DirName:    t.name,
			LocalPath:  localFile,
			RemotePath: remoteFile,
			Size:       info.Size(),
			Action:     "would_upload",
		})
		return nil
	}

	uploadStart := time.Now()
	s.prog.beginFileUpload(t, localFile, rel, info.Size(), uploadStart.UTC())

	remoteParent := path.Dir(remoteFile)
	if !ensuredDirs[remoteParent] {
		if err := t.prov.Mkdir(ctx, remoteParent); err != nil {
			s.log.Error("ensure remote dir failed", "tenant", t.tenant, "dir", remoteParent, "err", err)
			return fmt.Errorf("syncer: mkdir %s: %w", remoteParent, err)
		}
		ensuredDirs[remoteParent] = true
	}

	var rc io.ReadCloser
	var upSize int64
	var cleanup func()
	if t.filePlugin != nil {
		var err error
		rc, upSize, cleanup, err = t.filePlugin.OpenStream(ctx, localFile)
		if err != nil {
			s.log.Error("plugin stream open failed", "plugin", t.filePlugin.Name(), "path", localFile, "err", err)
			return fmt.Errorf("syncer: plugin %s %s: %w", t.filePlugin.Name(), localFile, err)
		}
	} else {
		f, err := os.Open(localFile)
		if err != nil {
			return fmt.Errorf("syncer: open %s: %w", localFile, err)
		}
		rc = f
		upSize = info.Size()
		cleanup = func() { _ = f.Close() }
	}
	defer cleanup()

	if _, err := t.prov.Put(ctx, remoteFile, rc, upSize, info.ModTime()); err != nil {
		s.log.Error("upload file failed", "tenant", t.tenant, "local", localFile, "remote", remoteFile, "err", err)
		return fmt.Errorf("syncer: put %s: %w", remoteFile, err)
	}

	if err := s.state.Set(FileRecord{
		LocalPath:     localFile,
		Size:          info.Size(),
		MtimeUnixNano: mtimeNano,
		RemotePath:    remoteFile,
		PluginsHash:   t.pluginsHash,
		UpdatedAt:     time.Now().UTC().Unix(),
	}); err != nil {
		return err
	}
	elapsed := time.Since(uploadStart)
	s.prog.finishFileUpload(t, localFile, rel, info.Size(), elapsed, time.Now().UTC())
	if s.onUploaded != nil {
		s.onUploaded(t.tenant, remoteFile)
	}

	s.log.Info("file synced", "tenant", t.tenant, "dir", t.name, "rel", rel, "remote", remoteFile, "size", upSize)

	summary.Uploaded++
	summary.Results = append(summary.Results, UploadResult{
		Tenant:     t.tenant,
		DirName:    t.name,
		LocalPath:  localFile,
		RemotePath: remoteFile,
		Size:       upSize,
		Action:     "uploaded",
	})
	return nil
}

func (s *Syncer) syncArchiveDir(ctx context.Context, t *dirTarget, dirPath string, subRel string, dryRun bool, summary *Summary) error {
	files, emptyCount, err := s.collectIncludedFiles(t, dirPath)
	if err != nil {
		return err
	}
	summary.SkippedEmpty += emptyCount
	if len(files) == 0 {
		s.log.Warn("skipping empty archive directory", "dir", t.name, "path", dirPath)
		return nil
	}

	treeHash, totalSize, maxMtime := computeTreeDigest(files)
	archRelName := t.archPlugin.RemoteName(t.name)
	remotePath := path.Join(t.remoteRoot, archRelName)
	if subRel != "" {
		subBase := path.Base(subRel)
		subDir := path.Dir(subRel)
		archRelName = t.archPlugin.RemoteName(subBase)
		remotePath = path.Join(t.remoteRoot, subDir, archRelName)
	}
	combinedHash := t.pluginsHash + ":" + treeHash

	if rec, ok := s.state.Get(dirPath); ok {
		if rec.RemotePath == remotePath && rec.PluginsHash == combinedHash {
			if !dryRun {
				for _, f := range files {
					s.prog.markFileSynced(t, f.LocalPath, f.Size)
				}
			}
			summary.SkippedUnchanged++
			return nil
		}
	}

	if dryRun {
		summary.Uploaded++
		summary.Results = append(summary.Results, UploadResult{
			Tenant:     t.tenant,
			DirName:    t.name,
			LocalPath:  dirPath,
			RemotePath: remotePath,
			Size:       totalSize,
			Action:     "would_upload",
		})
		return nil
	}

	uploadStart := time.Now()
	s.prog.beginArchiveUpload(t, archRelName, totalSize, uploadStart.UTC())

	remoteParent := path.Dir(remotePath)
	if err := t.prov.Mkdir(ctx, remoteParent); err != nil {
		s.log.Error("ensure remote archive dir failed", "tenant", t.tenant, "dir", remoteParent, "err", err)
		if !errors.Is(err, context.Canceled) {
			s.prog.recordFileError(t, err)
		}
		return fmt.Errorf("syncer: mkdir %s: %w", remoteParent, err)
	}

	rc, upSize, cleanup, err := t.archPlugin.OpenStream(ctx, dirPath)
	if err != nil {
		s.log.Error("archive+enc open failed", "tenant", t.tenant, "dir", dirPath, "err", err)
		if !errors.Is(err, context.Canceled) {
			s.prog.recordFileError(t, err)
		}
		return fmt.Errorf("syncer: archive+enc %s: %w", dirPath, err)
	}
	defer cleanup()

	mtime := time.Unix(0, maxMtime)
	if _, err := t.prov.Put(ctx, remotePath, rc, upSize, mtime); err != nil {
		s.log.Error("archive upload failed", "tenant", t.tenant, "local", dirPath, "remote", remotePath, "err", err)
		if !errors.Is(err, context.Canceled) {
			s.prog.recordFileError(t, err)
		}
		return fmt.Errorf("syncer: put archive %s: %w", remotePath, err)
	}

	if err := s.state.Set(FileRecord{
		LocalPath:     dirPath,
		Size:          totalSize,
		MtimeUnixNano: maxMtime,
		RemotePath:    remotePath,
		PluginsHash:   combinedHash,
		UpdatedAt:     time.Now().UTC().Unix(),
	}); err != nil {
		s.prog.recordFileError(t, err)
		return err
	}
	s.prog.finishArchiveUpload(t, files, archRelName, totalSize, time.Since(uploadStart), time.Now().UTC())
	if s.onUploaded != nil {
		s.onUploaded(t.tenant, remotePath)
	}

	summary.Uploaded++
	summary.Results = append(summary.Results, UploadResult{
		Tenant:     t.tenant,
		DirName:    t.name,
		LocalPath:  dirPath,
		RemotePath: remotePath,
		Size:       upSize,
		Action:     "uploaded",
	})
	return nil
}

func (s *Syncer) collectIncludedFiles(t *dirTarget, root string) ([]LocalFileInfo, int, error) {
	files, emptyCount, err := s.walkValidFiles(context.Background(), t, root, true)
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })
	return files, emptyCount, nil
}

func computeTreeDigest(files []LocalFileInfo) (hash string, totalSize int64, maxMtime int64) {
	h := sha256.New()
	for _, f := range files {
		totalSize += f.Size
		ns := f.ModTime.UnixNano()
		if ns > maxMtime {
			maxMtime = ns
		}
		sizeStr := strconv.FormatInt(f.Size, 10)
		nsStr := strconv.FormatInt(ns, 10)
		_, _ = h.Write([]byte(f.RelPath))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(sizeStr))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(nsStr))
		_, _ = h.Write([]byte{'\n'})
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum)[:16], totalSize, maxMtime
}

func (s *Syncer) cachedRemoteDir(
	ctx context.Context,
	t *dirTarget,
	remoteDir string,
	cache map[string]map[string]provider.Entry,
) (map[string]provider.Entry, error) {
	if m, ok := cache[remoteDir]; ok {
		return m, nil
	}
	entries, err := t.prov.List(ctx, remoteDir)
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			empty := make(map[string]provider.Entry)
			cache[remoteDir] = empty
			return empty, nil
		}
		return nil, fmt.Errorf("syncer: list remote %s: %w", remoteDir, err)
	}
	m := make(map[string]provider.Entry, len(entries))
	for _, e := range entries {
		m[e.Name] = e
	}
	cache[remoteDir] = m
	return m, nil
}
