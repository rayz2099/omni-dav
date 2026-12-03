package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

type syncJob struct {
	dirIdx  int
	path    string
	fullDir bool
}

func (s *Syncer) startTicker(
	ctx context.Context,
	idx int,
	t *dirTarget,
	jobs chan<- syncJob,
	queued *atomic.Int64,
	markOverflow func(int),
	wg *sync.WaitGroup,
) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				job := syncJob{dirIdx: idx, fullDir: true}
				enqueueJob(ctx, jobs, job, queued, markOverflow, s.log, t.name)
			}
		}
	}()
}

func (s *Syncer) startWatcher(
	ctx context.Context,
	idx int,
	t *dirTarget,
	jobs chan<- syncJob,
	queued *atomic.Int64,
	markOverflow func(int),
	wg *sync.WaitGroup,
) (*fsnotify.Watcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		s.log.Error("create fsnotify watcher failed", "dir", t.name, "err", err)
		return nil, fmt.Errorf("syncer: create watcher for %s: %w", t.name, err)
	}
	if err := s.addWatchRecursive(w, t, t.localPath); err != nil {
		_ = w.Close()
		s.log.Error("register recursive watch failed", "dir", t.name, "path", t.localPath, "err", err)
		return nil, fmt.Errorf("syncer: watch %s: %w", t.localPath, err)
	}

	var debMu sync.Mutex
	timers := make(map[string]*time.Timer)
	schedule := func(targetPath string, fullDir bool) {
		key := targetPath
		if t.isArchive || fullDir {
			key = "__dir__"
		}
		debMu.Lock()
		defer debMu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if prev, ok := timers[key]; ok {
			prev.Stop()
		}
		timers[key] = time.AfterFunc(t.debounce, func() {
			if ctx.Err() != nil {
				return
			}
			job := syncJob{dirIdx: idx, path: targetPath, fullDir: fullDir || t.isArchive}
			enqueueJob(ctx, jobs, job, queued, markOverflow, s.log, t.name)
		})
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			debMu.Lock()
			for _, tm := range timers {
				tm.Stop()
			}
			clear(timers)
			debMu.Unlock()
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				s.handleWatchEvent(w, t, ev, schedule)
			case wErr, ok := <-w.Errors:
				if !ok {
					return
				}
				s.log.Error("fsnotify watcher error", "dir", t.name, "err", wErr)
			}
		}
	}()
	return w, nil
}

func (s *Syncer) handleWatchEvent(
	w *fsnotify.Watcher,
	t *dirTarget,
	ev fsnotify.Event,
	schedule func(targetPath string, fullDir bool),
) {
	cleanPath := filepath.Clean(ev.Name)
	relOS, err := filepath.Rel(t.localPath, cleanPath)
	if err != nil {
		return
	}
	rel := filepath.ToSlash(relOS)
	if rel == "." {
		return
	}

	isInteresting := ev.Has(fsnotify.Create) || ev.Has(fsnotify.Write) || ev.Has(fsnotify.Rename)
	if t.isArchive && ev.Has(fsnotify.Remove) {
		isInteresting = true
	}
	if !isInteresting {
		return
	}

	info, lErr := os.Lstat(cleanPath)
	if lErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return
		}
		if t.isExcluded(rel, info.IsDir()) {
			return
		}
		if info.IsDir() {
			if ev.Has(fsnotify.Create) {
				if addErr := s.addWatchRecursive(w, t, cleanPath); addErr != nil {
					s.log.Error("add new subdir to watcher failed", "path", cleanPath, "err", addErr)
				}
				schedule(cleanPath, false)
			}
			return
		}
		schedule(cleanPath, false)
		return
	}

	if errors.Is(lErr, os.ErrNotExist) && t.isArchive && !t.isExcluded(rel, false) {
		schedule(t.localPath, true)
	}
}

func (s *Syncer) addWatchRecursive(w *fsnotify.Watcher, t *dirTarget, root string) error {
	return filepath.WalkDir(root, func(cur string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		relOS, relErr := filepath.Rel(t.localPath, cur)
		if relErr != nil {
			return relErr
		}
		rel := filepath.ToSlash(relOS)
		if rel != "." && t.isExcluded(rel, true) {
			return filepath.SkipDir
		}
		return w.Add(cur)
	})
}

func (s *Syncer) syncJobPath(ctx context.Context, t *dirTarget, targetPath string) error {
	info, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	relOS, err := filepath.Rel(t.localPath, targetPath)
	if err != nil {
		return err
	}
	rel := filepath.ToSlash(relOS)
	if rel != "." && t.isExcluded(rel, info.IsDir()) {
		return nil
	}
	sum := &Summary{}
	if err := s.syncSelection(ctx, t, rel, false, sum); err != nil {
		return err
	}
	if sum.Uploaded > 0 {
		s.log.Info("realtime sync uploaded", "dir", t.name, "path", rel, "uploaded", sum.Uploaded)
	}
	return nil
}

func enqueueJob(
	ctx context.Context,
	jobs chan<- syncJob,
	job syncJob,
	queued *atomic.Int64,
	markOverflow func(int),
	log *slog.Logger,
	dirName string,
) {
	if queued != nil {
		queued.Add(1)
	}
	select {
	case jobs <- job:
	case <-ctx.Done():
		if queued != nil {
			queued.Add(-1)
		}
	default:
		if queued != nil {
			queued.Add(-1)
		}
		// 有界队列满时不阻塞 fsnotify 循环，标记全量补扫并在下轮执行兜底同步。
		log.Warn("sync queue full, scheduling full rescan", "dir", dirName, "path", job.path)
		markOverflow(job.dirIdx)
	}
}

type excludeKind int

const (
	excludeBase excludeKind = iota
	excludePrefix
	excludePathGlob
)

type excludeRule struct {
	kind    excludeKind
	pattern string
}

func compileExcludeRules(patterns []string) ([]excludeRule, error) {
	rules := make([]excludeRule, 0, len(patterns))
	for _, raw := range patterns {
		slash := filepath.ToSlash(raw)
		p := strings.TrimSpace(slash)
		p = strings.TrimPrefix(p, "./")
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/**") {
			prefix := strings.TrimSuffix(p, "/**")
			rules = append(rules, excludeRule{kind: excludePrefix, pattern: prefix})
			continue
		}
		if strings.HasSuffix(p, "/") {
			prefix := strings.TrimSuffix(p, "/")
			rules = append(rules, excludeRule{kind: excludePrefix, pattern: prefix})
			continue
		}
		if !strings.Contains(p, "/") {
			if _, err := path.Match(p, "test"); err != nil {
				return nil, fmt.Errorf("invalid exclude pattern %q: %w", raw, err)
			}
			rules = append(rules, excludeRule{kind: excludeBase, pattern: p})
			continue
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == "" || seg == "**" {
				continue
			}
			if _, err := path.Match(seg, "test"); err != nil {
				return nil, fmt.Errorf("invalid exclude pattern %q segment %q: %w", raw, seg, err)
			}
		}
		rules = append(rules, excludeRule{kind: excludePathGlob, pattern: p})
	}
	return rules, nil
}

func (t *dirTarget) isExcluded(rel string, isDir bool) bool {
	if rel == "" || rel == "." {
		return false
	}
	base := path.Base(rel)
	if base == ".DS_Store" || base == ".git" || strings.HasPrefix(rel, ".git/") {
		return true
	}
	if t.skipHidden {
		for _, seg := range strings.Split(rel, "/") {
			if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
				return true
			}
		}
	}
	for _, rule := range t.excludes {
		switch rule.kind {
		case excludeBase:
			for _, seg := range strings.Split(rel, "/") {
				if ok, err := path.Match(rule.pattern, seg); err == nil && ok {
					return true
				}
			}
		case excludePrefix:
			if rel == rule.pattern || strings.HasPrefix(rel, rule.pattern+"/") {
				return true
			}
			if !strings.Contains(rule.pattern, "/") {
				for _, seg := range strings.Split(rel, "/") {
					if seg == rule.pattern {
						return true
					}
				}
			}
		case excludePathGlob:
			if matchGlob(rule.pattern, rel) {
				return true
			}
			if isDir && strings.HasPrefix(rule.pattern, rel+"/") {
				continue
			}
		}
	}
	return false
}

func matchGlob(pattern, target string) bool {
	patSegs := strings.Split(pattern, "/")
	tgtSegs := strings.Split(target, "/")
	return matchSegs(patSegs, tgtSegs)
}

func matchSegs(pat, tgt []string) bool {
	if len(pat) == 0 {
		return len(tgt) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(tgt); i++ {
			if matchSegs(pat[1:], tgt[i:]) {
				return true
			}
		}
		return false
	}
	if len(tgt) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], tgt[0])
	if err != nil || !ok {
		return false
	}
	return matchSegs(pat[1:], tgt[1:])
}
