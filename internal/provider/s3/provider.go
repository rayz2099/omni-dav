package s3

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
)

var (
	_ provider.StorageProvider = (*Provider)(nil)
	_ provider.HealthReporter  = (*Provider)(nil)
)

// Provider 实现基于 S3 兼容对象存储的 StorageProvider 与 HealthReporter。
// 同时支持单桶模式（可选 Prefix 隔离）与多桶模式，并通过纯被动熔断器隔离离线或不可达的内网节点。
type Provider struct {
	client       *minio.Client
	breaker      *passiveBreaker
	log          *slog.Logger
	bucket       string // 非空表示单桶模式；为空表示多桶模式（"/" 列举所有 Bucket）。
	prefix       string // 单桶模式下的对象键前缀，已剥离首尾 "/"。
	partSizeMB   int
	uploadThread int
}

// New 根据 S3Config 构造 S3 存储驱动。
// 显式指定 Region 与 MaxRetries=1，避免 minio-go 在内网不可达时触发 GetBucketLocation 探测与长尾重试循环。
func New(cfg config.S3Config, log *slog.Logger) (*Provider, error) {
	return newWithClock(cfg, log, nil)
}

// newWithClock 允许单元测试注入可控时钟以确定性验证熔断退避与半开恢复逻辑。
func newWithClock(cfg config.S3Config, log *slog.Logger, nowFn func() time.Time) (*Provider, error) {
	if log == nil {
		log = slog.Default()
	}

	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		return nil, fmt.Errorf("s3: endpoint is required")
	}
	parsed, err := url.Parse(rawEndpoint)
	if err != nil {
		return nil, fmt.Errorf("s3: invalid endpoint %q: %w", rawEndpoint, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("s3: endpoint %q must be a valid http/https URL with host", rawEndpoint)
	}
	secure := scheme == "https"

	bucket := strings.TrimSpace(cfg.Bucket)
	prefix := strings.Trim(cleanPOSIXPath(cfg.Prefix), "/")
	if prefix != "" && bucket == "" {
		return nil, fmt.Errorf("s3: prefix requires bucket to be set")
	}

	connectTimeout := cfg.EffectiveConnectTimeout()
	respHeaderTimeout := cfg.EffectiveResponseHeaderTimeout()

	// 自定义 Transport 严格收紧建连与响应头超时，防止不可达内网节点拖死 WebDAV 请求线程。
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   connectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureSkipVerify,
		},
	}

	lookup := minio.BucketLookupAuto
	if cfg.PathStyle != nil {
		if *cfg.PathStyle {
			lookup = minio.BucketLookupPath
		} else {
			lookup = minio.BucketLookupDNS
		}
	}

	// 空 AK/SK 时 minio-go 自动按匿名请求发送，无需额外分支降级。
	creds := credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")

	client, err := minio.New(parsed.Host, &minio.Options{
		Creds:        creds,
		Secure:       secure,
		Region:       cfg.EffectiveRegion(),
		BucketLookup: lookup,
		MaxRetries:   1,
		Transport:    transport,
	})
	if err != nil {
		return nil, fmt.Errorf("s3: init minio client for %q: %w", rawEndpoint, err)
	}

	breaker := newPassiveBreaker(breakerConfig{
		failureThreshold: cfg.EffectiveFailureThreshold(),
		cooldownInitial:  cfg.EffectiveCooldownInitial(),
		cooldownMax:      cfg.EffectiveCooldownMax(),
		endpoint:         rawEndpoint,
		log:              log,
		nowFn:            nowFn,
	})

	return &Provider{
		client:       client,
		breaker:      breaker,
		log:          log,
		bucket:       bucket,
		prefix:       prefix,
		partSizeMB:   cfg.EffectivePartSizeMB(),
		uploadThread: cfg.EffectiveUploadThread(),
	}, nil
}

// Name 返回驱动标识名称。
func (p *Provider) Name() string {
	return "s3"
}

// BreakerStatus 实现 provider.HealthReporter，暴露被动熔断器的实时状态快照。
func (p *Provider) BreakerStatus() provider.BreakerStatus {
	return p.breaker.Status()
}

// resolvedTarget 描述标准化 POSIX 路径解析后的 S3 目标位置。
type resolvedTarget struct {
	cleaned      string // 标准化后的 POSIX 路径（以 "/" 开头）。
	bucket       string
	key          string // 对象键（不含前导 "/"，目录场景不含尾随 "/"）。
	isRoot       bool   // 是否指向驱动挂载根 "/"。
	isBucketRoot bool   // 多桶模式下是否指向 "/<bucket>"。
}

// resolvePath 将 WebDAV 传入的 POSIX 路径映射为 S3 (bucket, key) 目标。
func (p *Provider) resolvePath(raw string) resolvedTarget {
	cleaned := cleanPOSIXPath(raw)

	// 单桶模式：挂载根 "/" 映射到 bucket/(prefix)。
	if p.bucket != "" {
		if cleaned == "/" {
			return resolvedTarget{
				cleaned: "/",
				bucket:  p.bucket,
				key:     p.prefix,
				isRoot:  true,
			}
		}
		rel := strings.TrimPrefix(cleaned, "/")
		key := rel
		if p.prefix != "" {
			key = p.prefix + "/" + rel
		}
		return resolvedTarget{
			cleaned: cleaned,
			bucket:  p.bucket,
			key:     key,
		}
	}

	// 多桶模式："/" 列举桶，"/<bucket>" 为桶根，"/<bucket>/<key>" 为桶内对象。
	if cleaned == "/" {
		return resolvedTarget{
			cleaned: "/",
			isRoot:  true,
		}
	}
	trimmed := strings.TrimPrefix(cleaned, "/")
	idx := strings.IndexByte(trimmed, '/')
	if idx < 0 {
		return resolvedTarget{
			cleaned:      cleaned,
			bucket:       trimmed,
			isBucketRoot: true,
		}
	}
	return resolvedTarget{
		cleaned: cleaned,
		bucket:  trimmed[:idx],
		key:     trimmed[idx+1:],
	}
}

// cleanPOSIXPath 将任意输入路径规范化为以 "/" 开头的 POSIX 路径。
func cleanPOSIXPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "/"
	}
	cleaned := path.Clean("/" + strings.ReplaceAll(trimmed, "\\", "/"))
	if cleaned == "." {
		return "/"
	}
	return cleaned
}

// cleanETag 去除 S3 ETag 外层双引号，与其他驱动保持一致的元信息格式。
func cleanETag(etag string) string {
	return strings.Trim(strings.TrimSpace(etag), "\"")
}
