package s3

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"

	"omni-dav/internal/provider"
)

// breakerConfig 定义被动熔断器的阈值与指数退避参数。
type breakerConfig struct {
	failureThreshold int
	cooldownInitial  time.Duration
	cooldownMax      time.Duration
	endpoint         string
	log              *slog.Logger
	nowFn            func() time.Time
}

// passiveBreaker 实现纯被动、零后台协程的断路器，用于隔离不可达的内网 S3 节点。
// 所有状态迁移仅在请求进入与返回时惰性计算，空闲时无任何定时器唤醒，避免笔记本休眠/电量损耗。
type passiveBreaker struct {
	failureThreshold int
	cooldownInitial  time.Duration
	cooldownMax      time.Duration
	endpoint         string
	log              *slog.Logger
	nowFn            func() time.Time

	mu                  sync.Mutex
	state               provider.BreakerState
	consecutiveFailures int
	nextRetryAt         time.Time
	currentCooldown     time.Duration
	lastError           string

	// probeInFlight 与 probeDone 用于半开状态下的并发探测合流：
	// 冷却期满后仅放行首个请求探测上游，其余并发请求等待该次探测结果，避免雪崩击穿不可达内网节点。
	probeInFlight bool
	probeDone     chan struct{}
}

// newPassiveBreaker 构造纯被动熔断器并规范化默认参数。
func newPassiveBreaker(cfg breakerConfig) *passiveBreaker {
	threshold := cfg.failureThreshold
	if threshold < 1 {
		threshold = 1
	}
	initCD := cfg.cooldownInitial
	if initCD <= 0 {
		initCD = 30 * time.Second
	}
	maxCD := cfg.cooldownMax
	if maxCD < initCD {
		maxCD = initCD
	}
	nowFn := cfg.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	log := cfg.log
	if log == nil {
		log = slog.Default()
	}
	return &passiveBreaker{
		failureThreshold: threshold,
		cooldownInitial:  initCD,
		cooldownMax:      maxCD,
		endpoint:         cfg.endpoint,
		log:              log,
		nowFn:            nowFn,
		state:            provider.BreakerClosed,
	}
}

// do 在熔断器保护下执行一次远端 S3 调用。
// 熔断打开且未过冷却期时在微秒级直接返回 *provider.UnavailableError，不触发任何网络 I/O。
func (b *passiveBreaker) do(ctx context.Context, fn func() error) error {
	isProbe, err := b.beforeCall(ctx)
	if err != nil {
		return err
	}

	callErr := fn()
	return b.afterCall(ctx, isProbe, callErr)
}

// beforeCall 检查当前熔断状态并决定放行、快速失败或等待正在进行的半开探测。
func (b *passiveBreaker) beforeCall(ctx context.Context) (isProbe bool, err error) {
	for {
		b.mu.Lock()
		now := b.nowFn()

		switch b.state {
		case provider.BreakerClosed:
			b.mu.Unlock()
			return false, nil

		case provider.BreakerOpen:
			if now.Before(b.nextRetryAt) {
				rem := b.nextRetryAt.Sub(now)
				lastErr := b.lastError
				b.mu.Unlock()
				return false, &provider.UnavailableError{
					RetryAfter: rem,
					Reason:     "s3 circuit breaker open: " + lastErr,
				}
			}
			// 冷却期已过，由当前请求独占半开探测资格。
			b.state = provider.BreakerHalfOpen
			b.probeInFlight = true
			b.probeDone = make(chan struct{})
			b.mu.Unlock()
			return true, nil

		case provider.BreakerHalfOpen:
			if !b.probeInFlight {
				b.probeInFlight = true
				b.probeDone = make(chan struct{})
				b.mu.Unlock()
				return true, nil
			}
			done := b.probeDone
			b.mu.Unlock()

			// 等待正在进行的半开探测完成，若调用方主动取消则立即退出。
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	}
}

// afterCall 根据调用结果更新熔断状态，并在半开探测结束时唤醒等待队列。
func (b *passiveBreaker) afterCall(ctx context.Context, isProbe bool, callErr error) error {
	if callErr == nil {
		b.recordSuccess(isProbe)
		return nil
	}

	// 调用方主动取消不反映后端健康度，严禁误触发熔断；若是半开探测则交回探测权。
	if isCallerCanceled(ctx, callErr) {
		if isProbe {
			b.releaseProbeWithoutResult()
		}
		return callErr
	}

	// 仅对网络/传输/超时类错误计入熔断；S3 HTTP 4xx（如 NoSuchKey/AccessDenied）说明服务端可达，
	// 若处于半开探测期甚至可视作连通性已恢复。
	if !isNetworkOrTimeoutErr(ctx, callErr) {
		if isProbe {
			b.recordSuccess(true)
		}
		return callErr
	}

	return b.recordFailure(isProbe, callErr)
}

// recordSuccess 将熔断器重置为闭合状态并清空退避计数。
func (b *passiveBreaker) recordSuccess(isProbe bool) {
	b.mu.Lock()
	prevState := b.state
	prevFailures := b.consecutiveFailures

	b.state = provider.BreakerClosed
	b.consecutiveFailures = 0
	b.currentCooldown = 0
	b.nextRetryAt = time.Time{}
	b.lastError = ""

	var done chan struct{}
	if isProbe && b.probeInFlight {
		b.probeInFlight = false
		done = b.probeDone
		b.probeDone = nil
	}
	b.mu.Unlock()

	if done != nil {
		close(done)
	}
	if prevState != provider.BreakerClosed {
		b.log.Info("s3 circuit breaker closed after probe success",
			slog.String("endpoint", b.endpoint),
			slog.String("prevState", string(prevState)),
			slog.Int("prevFailures", prevFailures),
		)
	}
}

// releaseProbeWithoutResult 在半开探测因调用方取消而中断时退回 Open 状态并唤醒其余等待者接力探测。
func (b *passiveBreaker) releaseProbeWithoutResult() {
	b.mu.Lock()
	var done chan struct{}
	if b.probeInFlight {
		b.probeInFlight = false
		done = b.probeDone
		b.probeDone = nil
		if b.state == provider.BreakerHalfOpen {
			b.state = provider.BreakerOpen
		}
	}
	b.mu.Unlock()

	if done != nil {
		close(done)
	}
}

// recordFailure 记录一次网络/超时故障；达到阈值或半开探测失败时打开熔断并按指数退避延长冷却期。
func (b *passiveBreaker) recordFailure(isProbe bool, callErr error) error {
	b.mu.Lock()
	now := b.nowFn()
	b.consecutiveFailures++
	b.lastError = callErr.Error()

	tripped := isProbe || b.consecutiveFailures >= b.failureThreshold
	var cd time.Duration
	var nextRetry time.Time
	failures := b.consecutiveFailures

	if tripped {
		cd = b.calcCooldown(failures)
		b.state = provider.BreakerOpen
		b.currentCooldown = cd
		b.nextRetryAt = now.Add(cd)
		nextRetry = b.nextRetryAt
	}

	var done chan struct{}
	if isProbe && b.probeInFlight {
		b.probeInFlight = false
		done = b.probeDone
		b.probeDone = nil
	}
	b.mu.Unlock()

	if done != nil {
		close(done)
	}

	if !tripped {
		return callErr
	}

	b.log.Warn("s3 circuit breaker opened on network/timeout error",
		slog.String("endpoint", b.endpoint),
		slog.Int("consecutiveFailures", failures),
		slog.Duration("cooldown", cd),
		slog.Time("nextRetryAt", nextRetry),
		slog.String("error", callErr.Error()),
	)
	return &provider.UnavailableError{
		RetryAfter: cd,
		Reason:     "s3 backend unreachable",
		Err:        callErr,
	}
}

// calcCooldown 计算指数退避冷却时长：cooldownInitial * 2^(n - threshold)，上限 cooldownMax。
func (b *passiveBreaker) calcCooldown(failures int) time.Duration {
	exp := failures - b.failureThreshold
	if exp <= 0 {
		return b.cooldownInitial
	}
	cd := b.cooldownInitial
	for i := 0; i < exp; i++ {
		if cd >= b.cooldownMax/2 {
			return b.cooldownMax
		}
		cd *= 2
	}
	if cd > b.cooldownMax {
		return b.cooldownMax
	}
	return cd
}

// Status 返回当前熔断器的实时只读快照，供 /status 与 /healthz 暴露可观测性。
func (b *passiveBreaker) Status() provider.BreakerStatus {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowFn()
	st := provider.BreakerStatus{
		State:               b.state,
		ConsecutiveFailures: b.consecutiveFailures,
		LastError:           b.lastError,
	}
	if b.state == provider.BreakerOpen && !b.nextRetryAt.IsZero() {
		t := b.nextRetryAt
		st.NextRetryAt = &t
		if rem := b.nextRetryAt.Sub(now); rem > 0 {
			secs := int(math.Ceil(rem.Seconds()))
			if secs < 1 {
				secs = 1
			}
			st.RetryAfterSeconds = secs
		}
	}
	return st
}

// isCallerCanceled 判断错误是否源自调用方主动取消上下文。
func isCallerCanceled(ctx context.Context, err error) bool {
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	return errors.Is(err, context.Canceled)
}

// isNetworkOrTimeoutErr 判断错误是否属于网络不可达、建连失败、TLS/响应头超时等传输层故障。
// 显式排除调用方取消与 S3 HTTP 4xx 业务错误，防止 404/403 误熔断正常后端。
func isNetworkOrTimeoutErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if isCallerCanceled(ctx, err) {
		return false
	}

	// 若为 S3 服务端返回的标准错误响应（尤其是 4xx），说明网络连接正常，不触发熔断。
	var minioErr minio.ErrorResponse
	if errors.As(err, &minioErr) && minioErr.StatusCode >= 400 && minioErr.StatusCode < 500 {
		return false
	}

	// 父 ctx 未被取消时的 DeadlineExceeded 属于建连/请求超时。
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// 常见底层 socket/路由不可达错误。
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	// *url.Error 本身实现 net.Error，需先解包判断内层错误或超时标志，避免误判非网络错误。
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return true
		}
		if errors.Is(urlErr.Err, io.EOF) || errors.Is(urlErr.Err, io.ErrUnexpectedEOF) {
			return true
		}
		return isNetworkOrTimeoutErr(ctx, urlErr.Err)
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	// 兜底匹配建连/握手/响应头阶段的非预期断连或超时提示（含 minio-go 将 io.EOF 改写后的文案）。
	msg := err.Error()
	if strings.Contains(msg, "TLS handshake timeout") ||
		strings.Contains(msg, "awaiting response headers") ||
		strings.Contains(msg, "Connection closed by foreign host") ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	return false
}
