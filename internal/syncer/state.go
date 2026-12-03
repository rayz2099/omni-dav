package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FileRecord 记录单个本地文件或归档目录最近一次成功上传的索引状态，用于增量同步比对。
type FileRecord struct {
	LocalPath     string `json:"localPath"`
	Size          int64  `json:"size"`
	MtimeUnixNano int64  `json:"mtimeUnixNano"`
	RemotePath    string `json:"remotePath"`
	PluginsHash   string `json:"pluginsHash"`
	UpdatedAt     int64  `json:"updatedAt,omitempty"`
}

type statePayload struct {
	Version int                   `json:"version"`
	Files   map[string]FileRecord `json:"files"`
}

// StateStore 持久化管理 state.json，采用内存锁与临时文件原子替换防止崩溃截断。
type StateStore struct {
	mu    sync.Mutex
	path  string
	files map[string]FileRecord
}

// NewStateStore 从指定路径加载同步状态索引；文件不存在时初始化空索引，JSON 损坏或读取失败显式报错。
func NewStateStore(statePath string) (*StateStore, error) {
	if strings.TrimSpace(statePath) == "" {
		return nil, errors.New("syncer: state path is required")
	}

	s := &StateStore{
		path:  filepath.Clean(statePath),
		files: make(map[string]FileRecord),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path 返回状态文件磁盘路径。
func (s *StateStore) Path() string {
	return s.path
}

// Get 读取指定本地路径的历史同步记录。
func (s *StateStore) Get(localPath string) (FileRecord, bool) {
	key := filepath.Clean(localPath)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.files[key]
	return rec, ok
}

// Set 更新单条记录并原子写盘；若写盘失败则回滚内存状态，保证索引与磁盘一致。
func (s *StateStore) Set(rec FileRecord) error {
	if strings.TrimSpace(rec.LocalPath) == "" {
		return errors.New("syncer: record localPath is required")
	}
	key := filepath.Clean(rec.LocalPath)
	rec.LocalPath = key

	s.mu.Lock()
	defer s.mu.Unlock()

	prev, hadPrev := s.files[key]
	s.files[key] = rec
	if err := s.persistLocked(); err != nil {
		if hadPrev {
			s.files[key] = prev
		} else {
			delete(s.files, key)
		}
		return fmt.Errorf("syncer: persist state for %s: %w", key, err)
	}
	return nil
}

// Snapshot 返回当前索引中所有记录的副本，供状态诊断与检查使用。
func (s *StateStore) Snapshot() map[string]FileRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]FileRecord, len(s.files))
	for k, v := range s.files {
		out[k] = v
	}
	return out
}

// ComputePluginsHash 计算生效插件链与加密密钥指纹的摘要；配置变更时自动触发受影响文件重新上传。
func ComputePluginsHash(plugins []string, encKey string) string {
	if len(plugins) == 0 {
		return "plain"
	}
	h := sha256.New()
	for _, p := range plugins {
		cleanPlugin := strings.TrimSpace(p)
		_, _ = h.Write([]byte(cleanPlugin))
		_, _ = h.Write([]byte{0})
	}
	cleanKey := strings.TrimSpace(encKey)
	_, _ = h.Write([]byte(cleanKey))
	sum := h.Sum(nil)
	return hex.EncodeToString(sum)[:16]
}

func (s *StateStore) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("syncer: read state file %s: %w", s.path, err)
	}
	if len(data) == 0 {
		return nil
	}

	var payload statePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("syncer: decode state file %s: %w", s.path, err)
	}
	for k, v := range payload.Files {
		cleanKey := filepath.Clean(k)
		v.LocalPath = cleanKey
		s.files[cleanKey] = v
	}
	return nil
}

func (s *StateStore) persistLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}

	payload := statePayload{
		Version: 1,
		Files:   s.files,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, filepath.Base(s.path)+".*.tmp")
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
