package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"omni-dav/internal/provider"
)

// Stat 获取单个文件、目录或桶的元信息；不存在时返回 provider.ErrNotFound。
func (p *Provider) Stat(ctx context.Context, rawPath string) (*provider.Entry, error) {
	target := p.resolvePath(rawPath)

	if target.isRoot {
		return &provider.Entry{
			Name:  "/",
			Path:  "/",
			IsDir: true,
		}, nil
	}

	if target.isBucketRoot {
		var exists bool
		err := p.breaker.do(ctx, func() error {
			var e error
			exists, e = p.client.BucketExists(ctx, target.bucket)
			return e
		})
		if err != nil {
			return nil, mapS3Error(err)
		}
		if !exists {
			return nil, fmt.Errorf("%w: bucket %q", provider.ErrNotFound, target.bucket)
		}
		return &provider.Entry{
			Name:  target.bucket,
			Path:  target.cleaned,
			IsDir: true,
		}, nil
	}

	// 优先按精确对象键查询；若命中文件直接返回。
	var info minio.ObjectInfo
	err := p.breaker.do(ctx, func() error {
		var e error
		info, e = p.client.StatObject(ctx, target.bucket, target.key, minio.StatObjectOptions{})
		return e
	})
	if err == nil {
		isDir := strings.HasSuffix(info.Key, "/")
		size := info.Size
		if isDir {
			size = 0
		}
		return &provider.Entry{
			Name:    path.Base(target.cleaned),
			Path:    target.cleaned,
			Size:    size,
			IsDir:   isDir,
			ModTime: info.LastModified,
			ETag:    cleanETag(info.ETag),
		}, nil
	}
	if !isNotFoundErr(err) {
		return nil, mapS3Error(err)
	}

	// 对象键不存在时，按 "key/" 前缀探测虚拟目录或 0 字节目录占位对象。
	dirPrefix := strings.TrimSuffix(target.key, "/") + "/"
	var foundDir bool
	var dirModTime time.Time
	err = p.breaker.do(ctx, func() error {
		listCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch := p.client.ListObjects(listCtx, target.bucket, minio.ListObjectsOptions{
			Prefix:    dirPrefix,
			Recursive: false,
			MaxKeys:   1,
		})
		for obj := range ch {
			if obj.Err != nil {
				return obj.Err
			}
			foundDir = true
			if obj.Key == dirPrefix {
				dirModTime = obj.LastModified
			}
			break
		}
		return nil
	})
	if err != nil {
		return nil, mapS3Error(err)
	}
	if !foundDir {
		return nil, fmt.Errorf("%w: %s", provider.ErrNotFound, target.cleaned)
	}
	return &provider.Entry{
		Name:    path.Base(target.cleaned),
		Path:    target.cleaned,
		IsDir:   true,
		ModTime: dirModTime,
	}, nil
}

// List 非递归列举指定目录下的直接子项；多桶模式根路径返回全部 Bucket 列表。
func (p *Provider) List(ctx context.Context, dirPath string) ([]provider.Entry, error) {
	target := p.resolvePath(dirPath)

	// 多桶模式根路径：列举所有 Bucket。
	if target.isRoot && target.bucket == "" {
		var buckets []minio.BucketInfo
		err := p.breaker.do(ctx, func() error {
			var e error
			buckets, e = p.client.ListBuckets(ctx)
			return e
		})
		if err != nil {
			return nil, mapS3Error(err)
		}
		entries := make([]provider.Entry, 0, len(buckets))
		for _, b := range buckets {
			entries = append(entries, provider.Entry{
				Name:       b.Name,
				Path:       "/" + b.Name,
				IsDir:      true,
				ModTime:    b.CreationDate,
				CreateTime: b.CreationDate,
			})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		return entries, nil
	}

	listPrefix := ""
	if target.key != "" {
		listPrefix = strings.TrimSuffix(target.key, "/") + "/"
	}

	var entries []provider.Entry
	err := p.breaker.do(ctx, func() error {
		listCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		ch := p.client.ListObjects(listCtx, target.bucket, minio.ListObjectsOptions{
			Prefix:    listPrefix,
			Recursive: false,
		})

		seen := make(map[string]int)
		entries = entries[:0]
		for obj := range ch {
			if obj.Err != nil {
				return obj.Err
			}
			// 跳过目录自身的 0 字节占位对象，避免出现同名自循环子项。
			if obj.Key == listPrefix {
				continue
			}
			rel := strings.TrimPrefix(obj.Key, listPrefix)
			if rel == "" {
				continue
			}
			isDir := strings.HasSuffix(rel, "/")
			name := strings.TrimSuffix(rel, "/")
			if name == "" || strings.Contains(name, "/") {
				continue
			}

			entryPath := path.Join(target.cleaned, name)
			// 同一目录可能同时存在虚拟前缀（CommonPrefixes）与 0 字节占位对象，需合并去重并保留有效 ModTime。
			if idx, ok := seen[name]; ok {
				if isDir {
					entries[idx].IsDir = true
					entries[idx].Size = 0
				}
				if entries[idx].ModTime.IsZero() && !obj.LastModified.IsZero() {
					entries[idx].ModTime = obj.LastModified
				}
				continue
			}

			size := obj.Size
			etag := cleanETag(obj.ETag)
			if isDir {
				size = 0
				etag = ""
			}
			seen[name] = len(entries)
			entries = append(entries, provider.Entry{
				Name:    name,
				Path:    entryPath,
				Size:    size,
				IsDir:   isDir,
				ModTime: obj.LastModified,
				ETag:    etag,
			})
		}
		return nil
	})
	if err != nil {
		return nil, mapS3Error(err)
	}
	return entries, nil
}

// Open 流式打开远端 S3 对象，支持 Range 断点续传读取。
// 通过 StatObject 与首字节探针将真实 HTTP GET 纳入熔断器保护，避免 minio-go 惰性打开掩盖网络故障。
func (p *Provider) Open(ctx context.Context, rawPath string, offset, length int64) (io.ReadCloser, *provider.Entry, error) {
	target := p.resolvePath(rawPath)
	if target.isRoot || target.isBucketRoot {
		return nil, nil, fmt.Errorf("%w: cannot open directory %s", provider.ErrNotSupported, target.cleaned)
	}

	var info minio.ObjectInfo
	err := p.breaker.do(ctx, func() error {
		var e error
		info, e = p.client.StatObject(ctx, target.bucket, target.key, minio.StatObjectOptions{})
		return e
	})
	if err != nil {
		return nil, nil, mapS3Error(err)
	}

	entry := &provider.Entry{
		Name:    path.Base(target.cleaned),
		Path:    target.cleaned,
		Size:    info.Size,
		IsDir:   false,
		ModTime: info.LastModified,
		ETag:    cleanETag(info.ETag),
	}

	start := offset
	if start < 0 {
		start = 0
	}
	// 空对象或起始偏移已达 EOF 时直接返回空流，避免向 S3 发送非法 Range 触发 416 错误。
	if info.Size == 0 || start >= info.Size {
		return io.NopCloser(bytes.NewReader(nil)), entry, nil
	}

	var opts minio.GetObjectOptions
	if start > 0 || length > 0 {
		end := info.Size - 1
		if length > 0 && start+length-1 < end {
			end = start + length - 1
		}
		if err := opts.SetRange(start, end); err != nil {
			return nil, nil, fmt.Errorf("s3: invalid range [%d, %d]: %w", start, end, err)
		}
	}

	var obj *minio.Object
	var firstBuf [1]byte
	var firstN int
	err = p.breaker.do(ctx, func() error {
		var e error
		obj, e = p.client.GetObject(ctx, target.bucket, target.key, opts)
		if e != nil {
			return e
		}
		// 预读 1 字节触发底层 HTTP GET，确保连接/响应头错误在 Open 阶段即被熔断器感知。
		firstN, e = obj.Read(firstBuf[:])
		if e != nil && !errors.Is(e, io.EOF) {
			_ = obj.Close()
			obj = nil
			return e
		}
		return nil
	})
	if err != nil {
		return nil, nil, mapS3Error(err)
	}

	if firstN == 0 {
		_ = obj.Close()
		return io.NopCloser(bytes.NewReader(nil)), entry, nil
	}
	return &prefixedReadCloser{
		Reader: io.MultiReader(bytes.NewReader(firstBuf[:firstN]), obj),
		closer: obj,
	}, entry, nil
}

// prefixedReadCloser 将预读的 1 字节前缀与底层流式响应拼接，关闭时释放底层 HTTP 连接。
type prefixedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r *prefixedReadCloser) Close() error {
	return r.closer.Close()
}

// Put 流式上传对象至 S3；大文件由 minio-go 按配置的分片大小与并发线程数自动执行 Multipart Upload。
func (p *Provider) Put(ctx context.Context, rawPath string, r io.Reader, size int64, mtime time.Time) (*provider.Entry, error) {
	target := p.resolvePath(rawPath)
	if target.isRoot || target.isBucketRoot {
		return nil, fmt.Errorf("%w: cannot put to %s", provider.ErrNotSupported, target.cleaned)
	}

	opts := minio.PutObjectOptions{
		PartSize:   uint64(p.partSizeMB) * 1024 * 1024,
		NumThreads: uint(p.uploadThread),
	}

	var info minio.UploadInfo
	err := p.breaker.do(ctx, func() error {
		var e error
		info, e = p.client.PutObject(ctx, target.bucket, target.key, r, size, opts)
		return e
	})
	if err != nil {
		return nil, mapS3Error(err)
	}

	modTime := info.LastModified
	if modTime.IsZero() {
		if !mtime.IsZero() {
			modTime = mtime
		} else {
			modTime = p.breaker.nowFn()
		}
	}
	finalSize := info.Size
	if finalSize == 0 && size > 0 {
		finalSize = size
	}
	return &provider.Entry{
		Name:    path.Base(target.cleaned),
		Path:    target.cleaned,
		Size:    finalSize,
		IsDir:   false,
		ModTime: modTime,
		ETag:    cleanETag(info.ETag),
	}, nil
}

// Mkdir 创建目录占位对象（0 字节 "key/"），拒绝在挂载根或桶根执行。
func (p *Provider) Mkdir(ctx context.Context, rawPath string) error {
	target := p.resolvePath(rawPath)
	if target.isRoot || target.isBucketRoot {
		return fmt.Errorf("%w: cannot mkdir at %s", provider.ErrNotSupported, target.cleaned)
	}

	dirKey := strings.TrimSuffix(target.key, "/") + "/"
	err := p.breaker.do(ctx, func() error {
		_, e := p.client.PutObject(ctx, target.bucket, dirKey, bytes.NewReader(nil), 0, minio.PutObjectOptions{
			ContentType: "application/x-directory",
		})
		return e
	})
	return mapS3Error(err)
}

// Remove 删除单个对象或递归删除目录下的全部对象；目标不存在时返回 provider.ErrNotFound。
func (p *Provider) Remove(ctx context.Context, rawPath string) error {
	target := p.resolvePath(rawPath)
	if target.isRoot || target.isBucketRoot {
		return fmt.Errorf("%w: cannot remove %s", provider.ErrNotSupported, target.cleaned)
	}

	// 先探测是否为精确文件对象。
	err := p.breaker.do(ctx, func() error {
		_, e := p.client.StatObject(ctx, target.bucket, target.key, minio.StatObjectOptions{})
		return e
	})
	if err == nil {
		rmErr := p.breaker.do(ctx, func() error {
			return p.client.RemoveObject(ctx, target.bucket, target.key, minio.RemoveObjectOptions{})
		})
		return mapS3Error(rmErr)
	}
	if !isNotFoundErr(err) {
		return mapS3Error(err)
	}

	// 非单文件时按目录前缀递归枚举并批量删除。
	dirPrefix := strings.TrimSuffix(target.key, "/") + "/"
	var keys []minio.ObjectInfo
	err = p.breaker.do(ctx, func() error {
		listCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch := p.client.ListObjects(listCtx, target.bucket, minio.ListObjectsOptions{
			Prefix:    dirPrefix,
			Recursive: true,
		})
		keys = keys[:0]
		for obj := range ch {
			if obj.Err != nil {
				return obj.Err
			}
			keys = append(keys, obj)
		}
		return nil
	})
	if err != nil {
		return mapS3Error(err)
	}
	if len(keys) == 0 {
		return fmt.Errorf("%w: %s", provider.ErrNotFound, target.cleaned)
	}

	err = p.breaker.do(ctx, func() error {
		rmCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		objectsCh := make(chan minio.ObjectInfo)
		go func() {
			defer close(objectsCh)
			for _, obj := range keys {
				select {
				case objectsCh <- obj:
				case <-rmCtx.Done():
					return
				}
			}
		}()

		for rErr := range p.client.RemoveObjects(rmCtx, target.bucket, objectsCh, minio.RemoveObjectsOptions{}) {
			if rErr.Err != nil {
				return rErr.Err
			}
		}
		return nil
	})
	return mapS3Error(err)
}

// Copy 执行 S3 服务端复制，支持单文件与目录前缀递归复制。
func (p *Provider) Copy(ctx context.Context, srcPath, dstPath string) error {
	src := p.resolvePath(srcPath)
	dst := p.resolvePath(dstPath)
	if src.isRoot || src.isBucketRoot || dst.isRoot || dst.isBucketRoot {
		return fmt.Errorf("%w: cannot copy between %s and %s", provider.ErrNotSupported, src.cleaned, dst.cleaned)
	}

	// 优先按单文件探测并服务端复制。
	err := p.breaker.do(ctx, func() error {
		_, e := p.client.StatObject(ctx, src.bucket, src.key, minio.StatObjectOptions{})
		return e
	})
	if err == nil {
		cpErr := p.breaker.do(ctx, func() error {
			_, e := p.client.CopyObject(ctx,
				minio.CopyDestOptions{Bucket: dst.bucket, Object: dst.key},
				minio.CopySrcOptions{Bucket: src.bucket, Object: src.key},
			)
			return e
		})
		return mapS3Error(cpErr)
	}
	if !isNotFoundErr(err) {
		return mapS3Error(err)
	}

	// 非单文件时递归列举源目录前缀并逐对象执行服务端复制。
	srcPrefix := strings.TrimSuffix(src.key, "/") + "/"
	dstPrefix := strings.TrimSuffix(dst.key, "/") + "/"
	var objs []minio.ObjectInfo
	err = p.breaker.do(ctx, func() error {
		listCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch := p.client.ListObjects(listCtx, src.bucket, minio.ListObjectsOptions{
			Prefix:    srcPrefix,
			Recursive: true,
		})
		objs = objs[:0]
		for obj := range ch {
			if obj.Err != nil {
				return obj.Err
			}
			objs = append(objs, obj)
		}
		return nil
	})
	if err != nil {
		return mapS3Error(err)
	}
	if len(objs) == 0 {
		return fmt.Errorf("%w: %s", provider.ErrNotFound, src.cleaned)
	}

	for _, obj := range objs {
		rel := strings.TrimPrefix(obj.Key, srcPrefix)
		targetKey := dstPrefix + rel
		cpErr := p.breaker.do(ctx, func() error {
			_, e := p.client.CopyObject(ctx,
				minio.CopyDestOptions{Bucket: dst.bucket, Object: targetKey},
				minio.CopySrcOptions{Bucket: src.bucket, Object: obj.Key},
			)
			return e
		})
		if cpErr != nil {
			return mapS3Error(cpErr)
		}
	}
	return nil
}

// Move 通过服务端 Copy + Remove 组合实现 S3 对象或目录的移动与重命名。
func (p *Provider) Move(ctx context.Context, srcPath, dstPath string) error {
	src := p.resolvePath(srcPath)
	dst := p.resolvePath(dstPath)
	if src.isRoot || src.isBucketRoot || dst.isRoot || dst.isBucketRoot {
		return fmt.Errorf("%w: cannot move between %s and %s", provider.ErrNotSupported, src.cleaned, dst.cleaned)
	}
	if src.cleaned == dst.cleaned {
		return nil
	}
	if err := p.Copy(ctx, srcPath, dstPath); err != nil {
		return err
	}
	return p.Remove(ctx, srcPath)
}

// isNotFoundErr 判断错误是否为 S3 返回的 404 / NoSuchKey / NoSuchBucket。
func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, provider.ErrNotFound) {
		return true
	}
	var minioErr minio.ErrorResponse
	if errors.As(err, &minioErr) {
		return minioErr.StatusCode == http.StatusNotFound ||
			minioErr.Code == "NoSuchKey" ||
			minioErr.Code == "NoSuchBucket"
	}
	return false
}

// mapS3Error 将 S3 404 类错误统一映射为 provider.ErrNotFound，其余错误保持原样返回。
func mapS3Error(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrUnavailable) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrNotSupported) {
		return err
	}
	var minioErr minio.ErrorResponse
	if errors.As(err, &minioErr) {
		if minioErr.StatusCode == http.StatusNotFound ||
			minioErr.Code == "NoSuchKey" ||
			minioErr.Code == "NoSuchBucket" {
			return fmt.Errorf("%w: %s", provider.ErrNotFound, minioErr.Message)
		}
	}
	return err
}
