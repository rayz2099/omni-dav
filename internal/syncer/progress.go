package syncer

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	stateIdle     = "idle"
	stateScanning = "scanning"
	stateSyncing  = "syncing"
	stateError    = "error"
)

// StatusReport 汇总整个同步引擎运行期、已配置租户与各配置目录的实时同步进度，供 HTTP /status 与 CLI 展示。
type StatusReport struct {
	Hostname      string        `json:"hostname"`
	Tenants       []string      `json:"tenants"`
	StartedAt     time.Time     `json:"startedAt"`
	UptimeSeconds int64         `json:"uptimeSeconds"`
	QueueLength   int           `json:"queueLength"`
	Dirs          []DirProgress `json:"dirs"`
}

// DirProgress 描述单个配置目录的存量/增量同步统计、当前传输文件、累计有效吞吐与最近错误信息。
type DirProgress struct {
	Tenant               string    `json:"tenant"`
	Name                 string    `json:"name"`
	LocalPath            string    `json:"localPath"`
	RemotePath           string    `json:"remotePath"`
	Watch                bool      `json:"watch"`
	Interval             string    `json:"interval"`
	State                string    `json:"state"`
	TotalFiles           int       `json:"totalFiles"`
	TotalBytes           int64     `json:"totalBytes"`
	SyncedFiles          int       `json:"syncedFiles"`
	SyncedBytes          int64     `json:"syncedBytes"`
	PendingFiles         int       `json:"pendingFiles"`
	PendingBytes         int64     `json:"pendingBytes"`
	PercentFiles         float64   `json:"percentFiles"`
	PercentBytes         float64   `json:"percentBytes"`
	SessionUploadedFiles int       `json:"sessionUploadedFiles"`
	SessionUploadedBytes int64     `json:"sessionUploadedBytes"`
	FailedFiles          int       `json:"failedFiles"`
	SpeedBytesPerSec     float64   `json:"speedBytesPerSec"`
	ETASeconds           int64     `json:"etaSeconds"`
	CurrentFile          string    `json:"currentFile,omitempty"`
	CurrentFileSize      int64     `json:"currentFileSize"`
	CurrentFileStartedAt time.Time `json:"currentFileStartedAt,omitzero"`
	LastSyncedFile       string    `json:"lastSyncedFile,omitempty"`
	LastSyncedAt         time.Time `json:"lastSyncedAt,omitzero"`
	LastError            string    `json:"lastError,omitempty"`
}

type trackedFile struct {
	size   int64
	synced bool
}

type dirProgressState struct {
	tenant               string
	name                 string
	localPath            string
	remotePath           string
	watch                bool
	interval             string
	state                string
	files                map[string]trackedFile
	totalFiles           int
	totalBytes           int64
	syncedFiles          int
	syncedBytes          int64
	sessionUploadedFiles int
	sessionUploadedBytes int64
	failedFiles          int
	uploadDur            time.Duration
	currentFile          string
	currentFileSize      int64
	currentFileStartedAt time.Time
	lastSyncedFile       string
	lastSyncedAt         time.Time
	lastError            string
}

// progressTracker 使用独立互斥锁与 <tenant>/<dirName> 组合键维护各目录同步进度，
// 防止不同租户配置同名目录时进度状态互相覆盖，同时保证后台写入与 HTTP /status 读取并发安全。
type progressTracker struct {
	mu        sync.Mutex
	startedAt time.Time
	order     []string
	dirs      map[string]*dirProgressState
}

func dirProgressKey(t *dirTarget) string {
	return t.tenant + "/" + t.name
}

func newProgressTracker(targets []*dirTarget, now time.Time) *progressTracker {
	pt := &progressTracker{
		startedAt: now,
		order:     make([]string, 0, len(targets)),
		dirs:      make(map[string]*dirProgressState, len(targets)),
	}
	for _, t := range targets {
		key := dirProgressKey(t)
		pt.order = append(pt.order, key)
		pt.dirs[key] = &dirProgressState{
			tenant:     t.tenant,
			name:       t.name,
			localPath:  t.localPath,
			remotePath: t.remoteRoot,
			watch:      t.watch,
			interval:   t.interval.String(),
			state:      stateIdle,
			files:      make(map[string]trackedFile),
		}
	}
	return pt
}

func (pt *progressTracker) setStartedAt(now time.Time) {
	pt.mu.Lock()
	pt.startedAt = now
	pt.mu.Unlock()
}

func (pt *progressTracker) beginDirScan(t *dirTarget) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.state = stateScanning
		dp.currentFile = ""
		dp.currentFileSize = 0
		dp.currentFileStartedAt = time.Time{}
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) applySnapshot(t *dirTarget, files map[string]trackedFile) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	defer pt.mu.Unlock()

	dp, ok := pt.dirs[key]
	if !ok {
		return
	}
	dp.files = files
	dp.totalFiles = 0
	dp.totalBytes = 0
	dp.syncedFiles = 0
	dp.syncedBytes = 0
	for _, tf := range files {
		dp.totalFiles++
		dp.totalBytes += tf.size
		if tf.synced {
			dp.syncedFiles++
			dp.syncedBytes += tf.size
		}
	}
}

func (dp *dirProgressState) upsertFileLocked(key string, size int64, synced bool) {
	if prev, exists := dp.files[key]; exists {
		dp.totalFiles--
		dp.totalBytes -= prev.size
		if prev.synced {
			dp.syncedFiles--
			dp.syncedBytes -= prev.size
		}
	}
	dp.files[key] = trackedFile{size: size, synced: synced}
	dp.totalFiles++
	dp.totalBytes += size
	if synced {
		dp.syncedFiles++
		dp.syncedBytes += size
	}
}

func (pt *progressTracker) markFileSynced(t *dirTarget, localFile string, size int64) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.upsertFileLocked(localFile, size, true)
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) beginFileUpload(t *dirTarget, localFile, rel string, size int64, startedAt time.Time) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		// 仅在文件尚未入账或大小发生变化时标记为待上传，避免重复上传路径把已计入基线清零后再累加失真。
		prev, exists := dp.files[localFile]
		if !exists || prev.size != size {
			dp.upsertFileLocked(localFile, size, false)
		} else if prev.synced {
			dp.upsertFileLocked(localFile, size, false)
		}
		dp.state = stateSyncing
		dp.currentFile = rel
		dp.currentFileSize = size
		dp.currentFileStartedAt = startedAt
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) finishFileUpload(t *dirTarget, localFile, rel string, size int64, elapsed time.Duration, finishedAt time.Time) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.upsertFileLocked(localFile, size, true)
		dp.sessionUploadedFiles++
		dp.sessionUploadedBytes += size
		if elapsed <= 0 {
			// 防止内存 mock 极快返回导致除零，确保累计吞吐与 ETA 在任何有效上传后都可计算。
			elapsed = time.Microsecond
		}
		dp.uploadDur += elapsed
		dp.lastSyncedFile = rel
		dp.lastSyncedAt = finishedAt
		dp.currentFile = ""
		dp.currentFileSize = 0
		dp.currentFileStartedAt = time.Time{}
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) beginArchiveUpload(t *dirTarget, rel string, totalSize int64, startedAt time.Time) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.state = stateSyncing
		dp.currentFile = rel
		dp.currentFileSize = totalSize
		dp.currentFileStartedAt = startedAt
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) finishArchiveUpload(t *dirTarget, files []LocalFileInfo, rel string, totalSize int64, elapsed time.Duration, finishedAt time.Time) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		for _, f := range files {
			dp.upsertFileLocked(f.LocalPath, f.Size, true)
		}
		dp.sessionUploadedFiles += len(files)
		dp.sessionUploadedBytes += totalSize
		if elapsed <= 0 {
			elapsed = time.Microsecond
		}
		dp.uploadDur += elapsed
		dp.lastSyncedFile = rel
		dp.lastSyncedAt = finishedAt
		dp.currentFile = ""
		dp.currentFileSize = 0
		dp.currentFileStartedAt = time.Time{}
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) recordFileError(t *dirTarget, err error) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.failedFiles++
		dp.lastError = err.Error()
		dp.currentFile = ""
		dp.currentFileSize = 0
		dp.currentFileStartedAt = time.Time{}
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) finishDirScan(t *dirTarget, err error) {
	key := dirProgressKey(t)
	pt.mu.Lock()
	if dp, ok := pt.dirs[key]; ok {
		dp.currentFile = ""
		dp.currentFileSize = 0
		dp.currentFileStartedAt = time.Time{}
		if err != nil && !errors.Is(err, context.Canceled) {
			dp.state = stateError
			dp.lastError = err.Error()
		} else {
			dp.state = stateIdle
		}
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) snapshot(hostname string, tenants []string, queueLen int, now time.Time) StatusReport {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	uptime := int64(now.Sub(pt.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	dirs := make([]DirProgress, 0, len(pt.order))
	for _, key := range pt.order {
		dp := pt.dirs[key]
		pendingFiles := max(0, dp.totalFiles-dp.syncedFiles)
		pendingBytes := max(0, dp.totalBytes-dp.syncedBytes)

		pctFiles := calcPercent(float64(dp.syncedFiles), float64(dp.totalFiles))
		pctBytes := calcPercent(float64(dp.syncedBytes), float64(dp.totalBytes))

		var speed float64
		if dp.uploadDur > 0 && dp.sessionUploadedBytes > 0 {
			speed = float64(dp.sessionUploadedBytes) / dp.uploadDur.Seconds()
		}
		var eta int64
		if pendingBytes > 0 && speed > 0 {
			eta = int64(math.Ceil(float64(pendingBytes) / speed))
		}

		dirs = append(dirs, DirProgress{
			Tenant:               dp.tenant,
			Name:                 dp.name,
			LocalPath:            dp.localPath,
			RemotePath:           dp.remotePath,
			Watch:                dp.watch,
			Interval:             dp.interval,
			State:                dp.state,
			TotalFiles:           dp.totalFiles,
			TotalBytes:           dp.totalBytes,
			SyncedFiles:          dp.syncedFiles,
			SyncedBytes:          dp.syncedBytes,
			PendingFiles:         pendingFiles,
			PendingBytes:         pendingBytes,
			PercentFiles:         pctFiles,
			PercentBytes:         pctBytes,
			SessionUploadedFiles: dp.sessionUploadedFiles,
			SessionUploadedBytes: dp.sessionUploadedBytes,
			FailedFiles:          dp.failedFiles,
			SpeedBytesPerSec:     speed,
			ETASeconds:           eta,
			CurrentFile:          dp.currentFile,
			CurrentFileSize:      dp.currentFileSize,
			CurrentFileStartedAt: dp.currentFileStartedAt,
			LastSyncedFile:       dp.lastSyncedFile,
			LastSyncedAt:         dp.lastSyncedAt,
			LastError:            dp.lastError,
		})
	}

	tenantList := make([]string, len(tenants))
	copy(tenantList, tenants)

	return StatusReport{
		Hostname:      hostname,
		Tenants:       tenantList,
		StartedAt:     pt.startedAt,
		UptimeSeconds: uptime,
		QueueLength:   queueLen,
		Dirs:          dirs,
	}
}

func calcPercent(done, total float64) float64 {
	if total <= 0 {
		return 0
	}
	pct := done * 100.0 / total
	if pct > 100.0 {
		return 100.0
	}
	return math.Round(pct*100) / 100
}

// Status 返回当前同步器与各配置目录的实时进度快照，可安全与后台同步任务并发调用。
func (s *Syncer) Status() StatusReport {
	qLen := int(s.queuedJobs.Load() + s.overflowCount.Load())
	if qLen < 0 {
		qLen = 0
	}
	host := s.cfg.EffectiveHostname()
	tenants := s.cfg.TenantNames()
	now := time.Now().UTC()
	return s.prog.snapshot(host, tenants, qLen, now)
}

// QueueLength 返回当前在队列与溢出补扫集合中等待处理的任务总数。
func (s *Syncer) QueueLength() int {
	qLen := int(s.queuedJobs.Load() + s.overflowCount.Load())
	if qLen < 0 {
		return 0
	}
	return qLen
}

func (s *Syncer) refreshAllBaselines(ctx context.Context) error {
	for _, t := range s.targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.refreshDirBaseline(ctx, t); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			// 仅记录基线统计异常并由后续实际同步流程显式暴露错误，避免阻塞其他目录初始化进度。
			s.log.Warn("initial baseline scan error", "tenant", t.tenant, "dir", t.name, "err", err)
		}
	}
	return nil
}

func (s *Syncer) refreshDirBaseline(ctx context.Context, t *dirTarget) error {
	s.prog.beginDirScan(t)
	snap, err := s.collectProgressSnapshot(ctx, t)
	if err != nil {
		s.prog.finishDirScan(t, err)
		return err
	}
	s.prog.applySnapshot(t, snap)
	s.prog.finishDirScan(t, nil)
	return nil
}

// collectProgressSnapshot 统计本地有效文件并与 state.json 比对，确保重启进程后仍保留历史已同步进度。
func (s *Syncer) collectProgressSnapshot(ctx context.Context, t *dirTarget) (map[string]trackedFile, error) {
	files, _, err := s.walkValidFiles(ctx, t, t.localPath, false)
	if err != nil {
		return nil, err
	}
	snap := make(map[string]trackedFile, len(files))
	if t.isArchive {
		treeHash, _, _ := computeTreeDigest(files)
		archRel := t.archPlugin.RemoteName(t.name)
		archRemote := filepath.ToSlash(filepath.Join(t.remoteRoot, archRel))
		rec, ok := s.state.Get(t.localPath)
		combinedHash := t.pluginsHash + ":" + treeHash
		synced := ok && rec.RemotePath == archRemote && rec.PluginsHash == combinedHash
		for _, f := range files {
			snap[f.LocalPath] = trackedFile{size: f.Size, synced: synced}
		}
		return snap, nil
	}

	for _, f := range files {
		rec, ok := s.state.Get(f.LocalPath)
		synced := false
		if ok {
			mtimeNano := f.ModTime.UnixNano()
			if rec.Size == f.Size && rec.MtimeUnixNano == mtimeNano && rec.RemotePath == f.RemotePath && rec.PluginsHash == t.pluginsHash {
				synced = true
			}
		}
		snap[f.LocalPath] = trackedFile{size: f.Size, synced: synced}
	}
	return snap, nil
}

// walkValidFiles 复用统一过滤逻辑扫描有效常规非空文件，供基线进度统计与目录收集共用。
func (s *Syncer) walkValidFiles(ctx context.Context, t *dirTarget, root string, warnEmpty bool) ([]LocalFileInfo, int, error) {
	var files []LocalFileInfo
	emptyCount := 0

	err := filepath.WalkDir(root, func(cur string, d fs.DirEntry, walkErr error) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return walkErr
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
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if info.Size() == 0 {
			if warnEmpty {
				s.log.Warn("skipping 0-byte file due to provider constraint", "tenant", t.tenant, "dir", t.name, "path", cur)
			}
			emptyCount++
			return nil
		}
		files = append(files, LocalFileInfo{
			RelPath:    rel,
			LocalPath:  cur,
			RemotePath: t.remoteFilePath(rel),
			Size:       info.Size(),
			ModTime:    info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return files, emptyCount, nil
}
