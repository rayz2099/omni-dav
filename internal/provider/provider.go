package provider

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrNotFound 表示目标文件或目录在远端存储中不存在。
	ErrNotFound = errors.New("provider: path not found")
	// ErrNotSupported 表示当前存储驱动不支持该操作（例如不支持远端服务端复制）。
	ErrNotSupported = errors.New("provider: operation not supported")
	// ErrAlreadyExists 表示目标路径已存在且当前操作不允许覆盖。
	ErrAlreadyExists = errors.New("provider: path already exists")
)

// Entry 描述远端存储中的单个文件或目录元信息。
// 各网盘驱动需将自身返回的私有字段统一映射为该结构，且 Path 必须为剥离驱动根目录前缀后的标准化 POSIX 路径（以 "/" 开头）。
type Entry struct {
	Name       string
	Path       string
	Size       int64
	IsDir      bool
	ModTime    time.Time
	CreateTime time.Time
	ETag       string
}

// StorageProvider 定义统一后端存储抽象接口。
// 通过最小完备操作集解耦 WebDAV 协议层、本地同步引擎与各云盘私有 API，后续扩展新云盘只需实现该接口。
type StorageProvider interface {
	// Name 返回驱动标识名称（如 "baidu"），用于 TokenStore 索引与结构化日志字段。
	Name() string
	// Stat 获取单个文件或目录元信息；目标不存在时必须返回 ErrNotFound。
	Stat(ctx context.Context, path string) (*Entry, error)
	// List 列举指定目录下的所有直接子项；驱动内部必须处理分页拉取直到完整返回。
	List(ctx context.Context, dirPath string) ([]Entry, error)
	// Open 打开远端文件流式读取；offset >= 0 为起始字节偏移，length <= 0（推荐 -1）表示读取至 EOF。
	Open(ctx context.Context, path string, offset, length int64) (io.ReadCloser, *Entry, error)
	// Put 流式上传文件到目标路径并覆盖同名文件；size < 0 表示未知长度流，mtime 为零值时由驱动决定默认时间戳。
	Put(ctx context.Context, path string, r io.Reader, size int64, mtime time.Time) (*Entry, error)
	// Mkdir 创建目录；若父目录不存在需逐级创建，目录已存在时幂等返回 nil。
	Mkdir(ctx context.Context, path string) error
	// Remove 删除远端文件或目录。
	Remove(ctx context.Context, path string) error
	// Move 移动或重命名远端文件或目录。
	Move(ctx context.Context, src, dst string) error
	// Copy 在同一存储后端内复制文件或目录；若后端不支持则显式返回 ErrNotSupported。
	Copy(ctx context.Context, src, dst string) error
}
