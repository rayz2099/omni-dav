package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"omni-dav/internal/provider"
)

// Check 对比指定租户/目录（或全部目录）的本地文件与远端/state.json 状态差异，仅做只读诊断。
func (s *Syncer) Check(ctx context.Context, tenantFilter, selector string) ([]CheckItem, error) {
	selected, err := s.resolveSelector(tenantFilter, selector)
	if err != nil {
		return nil, err
	}

	var items []CheckItem
	for _, sel := range selected {
		dirItems, err := s.checkDir(ctx, sel.target, sel.subRel)
		if err != nil {
			return nil, err
		}
		items = append(items, dirItems...)
	}
	return items, nil
}

// ListPair 列举指定租户/目录（或全部目录）的本地待同步文件与远端已有文件，供 ls 命令展示比对。
func (s *Syncer) ListPair(ctx context.Context, tenantFilter, selector string) ([]DirListing, error) {
	selected, err := s.resolveSelector(tenantFilter, selector)
	if err != nil {
		return nil, err
	}

	out := make([]DirListing, 0, len(selected))
	for _, sel := range selected {
		listing, err := s.listOneDir(ctx, sel.target, sel.subRel)
		if err != nil {
			return nil, err
		}
		out = append(out, listing)
	}
	return out, nil
}

func (s *Syncer) listOneDir(ctx context.Context, t *dirTarget, subRel string) (DirListing, error) {
	scanLocal := t.localPath
	scanRemote := t.remoteRoot
	if subRel != "" {
		subOS := filepath.FromSlash(subRel)
		scanLocal = filepath.Join(t.localPath, subOS)
		scanRemote = path.Join(t.remoteRoot, subRel)
	}
	localFiles, _, err := s.collectIncludedFiles(t, scanLocal)
	if err != nil {
		return DirListing{}, err
	}
	remoteFiles, err := s.listRemoteTree(ctx, t.prov, scanRemote)
	if err != nil {
		return DirListing{}, err
	}
	return DirListing{
		Tenant:      t.tenant,
		DirName:     t.name,
		LocalRoot:   scanLocal,
		RemoteRoot:  scanRemote,
		Plugins:     append([]string(nil), t.cfg.Plugins...),
		LocalFiles:  localFiles,
		RemoteFiles: remoteFiles,
	}, nil
}

func (s *Syncer) checkDir(ctx context.Context, t *dirTarget, subRel string) ([]CheckItem, error) {
	scanLocal := t.localPath
	scanRemote := t.remoteRoot
	if subRel != "" {
		subOS := filepath.FromSlash(subRel)
		scanLocal = filepath.Join(t.localPath, subOS)
		scanRemote = path.Join(t.remoteRoot, subRel)
	}

	remoteFiles, err := s.listRemoteTree(ctx, t.prov, scanRemote)
	if err != nil {
		return nil, err
	}
	remoteByPath := make(map[string]provider.Entry, len(remoteFiles))
	for _, e := range remoteFiles {
		remoteByPath[e.Path] = e
	}

	if t.isArchive {
		return s.checkArchiveDir(t, scanLocal, subRel, remoteByPath)
	}

	var items []CheckItem
	seenRemote := make(map[string]bool)

	err = filepath.WalkDir(scanLocal, func(cur string, d fs.DirEntry, walkErr error) error {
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
		remoteFile := t.remoteFilePath(rel)
		seenRemote[remoteFile] = true

		if info.Size() == 0 {
			items = append(items, CheckItem{
				Tenant:     t.tenant,
				DirName:    t.name,
				RelPath:    rel,
				LocalPath:  cur,
				RemotePath: remoteFile,
				Status:     StatusEmptySkipped,
			})
			return nil
		}

		re, exists := remoteByPath[remoteFile]
		if !exists {
			items = append(items, CheckItem{
				Tenant:     t.tenant,
				DirName:    t.name,
				RelPath:    rel,
				LocalPath:  cur,
				RemotePath: remoteFile,
				LocalSize:  info.Size(),
				Status:     StatusMissing,
			})
			return nil
		}

		status := StatusSynced
		if rec, ok := s.state.Get(cur); ok {
			mtimeNano := info.ModTime().UnixNano()
			if rec.Size != info.Size() || rec.MtimeUnixNano != mtimeNano || rec.PluginsHash != t.pluginsHash {
				status = StatusModified
			}
		} else if t.filePlugin == nil && re.Size != info.Size() {
			status = StatusModified
		}

		items = append(items, CheckItem{
			Tenant:     t.tenant,
			DirName:    t.name,
			RelPath:    rel,
			LocalPath:  cur,
			RemotePath: remoteFile,
			LocalSize:  info.Size(),
			RemoteSize: re.Size,
			Status:     status,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	prefix := t.remoteRoot + "/"
	for _, re := range remoteFiles {
		if !seenRemote[re.Path] {
			items = append(items, CheckItem{
				Tenant:     t.tenant,
				DirName:    t.name,
				RelPath:    strings.TrimPrefix(re.Path, prefix),
				RemotePath: re.Path,
				RemoteSize: re.Size,
				Status:     StatusRemoteOnly,
			})
		}
	}
	return items, nil
}

func (s *Syncer) checkArchiveDir(
	t *dirTarget,
	scanLocal string,
	subRel string,
	remoteByPath map[string]provider.Entry,
) ([]CheckItem, error) {
	files, _, err := s.collectIncludedFiles(t, scanLocal)
	if err != nil {
		return nil, err
	}
	treeHash, totalSize, _ := computeTreeDigest(files)
	archName := t.archPlugin.RemoteName(t.name)
	remotePath := path.Join(t.remoteRoot, archName)
	if subRel != "" {
		subBase := path.Base(subRel)
		subDir := path.Dir(subRel)
		archName = t.archPlugin.RemoteName(subBase)
		remotePath = path.Join(t.remoteRoot, subDir, archName)
	}
	combinedHash := t.pluginsHash + ":" + treeHash

	re, exists := remoteByPath[remotePath]
	status := StatusSynced
	if !exists {
		status = StatusMissing
	} else if rec, ok := s.state.Get(scanLocal); !ok || rec.PluginsHash != combinedHash || rec.RemotePath != remotePath {
		status = StatusModified
	}

	return []CheckItem{{
		Tenant:     t.tenant,
		DirName:    t.name,
		RelPath:    archName,
		LocalPath:  scanLocal,
		RemotePath: remotePath,
		LocalSize:  totalSize,
		RemoteSize: re.Size,
		Status:     status,
	}}, nil
}

func (s *Syncer) listRemoteTree(ctx context.Context, prov provider.StorageProvider, root string) ([]provider.Entry, error) {
	var out []provider.Entry
	queue := []string{root}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		entries, err := prov.List(ctx, cur)
		if err != nil {
			if errors.Is(err, provider.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("syncer: list remote %s: %w", cur, err)
		}
		for _, e := range entries {
			if e.IsDir {
				queue = append(queue, e.Path)
			} else {
				out = append(out, e)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
