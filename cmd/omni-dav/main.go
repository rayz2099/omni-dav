package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"omni-dav/internal/config"
	"omni-dav/internal/dav"
	"omni-dav/internal/provider"
	"omni-dav/internal/provider/baidu"
	"omni-dav/internal/provider/s3"
	"omni-dav/internal/server"
	"omni-dav/internal/store"
	"omni-dav/internal/syncer"
)

func main() {
	logHandler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	root := newRootCmd(logger)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// newRootCmd 构建极简 CLI 根命令并注册全局 --config 标志。
func newRootCmd(log *slog.Logger) *cobra.Command {
	var cfgPath string

	root := &cobra.Command{
		Use:           "omni-dav",
		Short:         "Lightweight WebDAV gateway and multi-directory backup syncer",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.PersistentFlags().StringVarP(&cfgPath, "config", "c", "", "path to JSONC config file (default ~/.config/omni-dav/config.json)")

	root.AddCommand(
		newAuthCmd(&cfgPath, log),
		newServeCmd(&cfgPath, log),
		newPushCmd(&cfgPath, log),
		newLsCmd(&cfgPath, log),
		newCheckCmd(&cfgPath, log),
		newStatusCmd(&cfgPath),
		newKeygenCmd(&cfgPath),
		newEncryptCmd(&cfgPath),
		newDecryptCmd(&cfgPath),
	)
	return root
}

type runtimeDeps struct {
	cfg       *config.Config
	ts        *store.TokenStore
	providers map[string]provider.StorageProvider
	state     *syncer.StateStore
}

// loadRuntimeDeps 按配置初始化凭证存储、各租户存储后端（Baidu / S3）与状态索引；
// initProvider 为 true 时在启动期仅对需要 OAuth 验活的 Baidu 租户执行 Init，S3 租户保持被动连接避免内网离线阻塞启动。
func loadRuntimeDeps(ctx context.Context, cfgPath string, log *slog.Logger, initProvider bool) (*runtimeDeps, error) {
	cfg, err := loadConfigWithKey(cfgPath, log)
	if err != nil {
		return nil, err
	}

	var ts *store.TokenStore
	for _, tenant := range cfg.TenantNames() {
		if cfg.Tenants[tenant].Baidu != nil {
			ts, err = store.NewTokenStore(cfg.TokenStorePath, store.WithLogger(log))
			if err != nil {
				return nil, err
			}
			break
		}
	}

	providers, err := buildProviders(ctx, cfg, ts, log, initProvider)
	if err != nil {
		return nil, err
	}

	st, err := syncer.NewStateStore(cfg.StatePath)
	if err != nil {
		return nil, err
	}
	return &runtimeDeps{
		cfg:       cfg,
		ts:        ts,
		providers: providers,
		state:     st,
	}, nil
}

// buildProviders 按租户配置分发构造 Baidu 或 S3 存储后端；所有未知/空配置显式报错，不做静默降级。
func buildProviders(ctx context.Context, cfg *config.Config, ts *store.TokenStore, log *slog.Logger, initProvider bool) (map[string]provider.StorageProvider, error) {
	tenantNames := cfg.TenantNames()
	providers := make(map[string]provider.StorageProvider, len(tenantNames))
	for _, tenant := range tenantNames {
		tCfg := cfg.Tenants[tenant]
		switch {
		case tCfg.Baidu != nil:
			prov, pErr := baidu.NewProvider(tenant, *tCfg.Baidu, ts, baidu.WithLogger(log))
			if pErr != nil {
				return nil, fmt.Errorf("create baidu provider for tenant %q: %w", tenant, pErr)
			}
			if initProvider {
				if iErr := prov.Init(ctx); iErr != nil {
					return nil, fmt.Errorf("init baidu provider for tenant %q (if unauthenticated, run 'omni-dav auth --tenant %s' first): %w", tenant, tenant, iErr)
				}
			}
			providers[tenant] = prov
		case tCfg.S3 != nil:
			// S3 后端采用被动熔断机制，启动期不主动探测网络以确保内网离线时网关仍可秒级拉起。
			prov, pErr := s3.New(*tCfg.S3, log)
			if pErr != nil {
				return nil, fmt.Errorf("create s3 provider for tenant %q: %w", tenant, pErr)
			}
			providers[tenant] = prov
		default:
			return nil, fmt.Errorf("tenant %q has no supported storage provider configured", tenant)
		}
	}
	return providers, nil
}

// collectProviderBreakers 收集所有实现 provider.HealthReporter 的租户熔断器快照，供 /status 端点统一暴露。
func collectProviderBreakers(providers map[string]provider.StorageProvider) map[string]provider.BreakerStatus {
	if len(providers) == 0 {
		return nil
	}
	out := make(map[string]provider.BreakerStatus)
	for tenant, prov := range providers {
		if hr, ok := prov.(provider.HealthReporter); ok {
			out[tenant] = hr.BreakerStatus()
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type authProvider interface {
	AuthWithRefreshToken(ctx context.Context, refreshToken string) (*store.Token, *baidu.UInfoResp, error)
	StartDeviceAuth(ctx context.Context) (*baidu.DeviceCodeResp, error)
	PollDeviceAuth(ctx context.Context, dc *baidu.DeviceCodeResp) (*store.Token, *baidu.UInfoResp, error)
}

// newAuthCmd 提供按租户隔离的 Device Code 授权与 --refresh-token 验活入口；
// 强制要求显式指定 --tenant，避免多账号场景下误写默认凭证键。
func newAuthCmd(cfgPath *string, log *slog.Logger) *cobra.Command {
	var tenant string
	var refreshToken string
	var useDevice bool

	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Authenticate a Baidu Netdisk tenant and persist tokens",
		RunE: func(cmd *cobra.Command, args []string) error {
			cleanTenant := strings.TrimSpace(tenant)
			if cleanTenant == "" {
				return errors.New("auth requires --tenant <name> (e.g. omni-dav auth --tenant main)")
			}
			if err := config.ValidateTenantName(cleanTenant); err != nil {
				return fmt.Errorf("invalid --tenant %q: %w", cleanTenant, err)
			}

			hasRT := strings.TrimSpace(refreshToken) != ""
			// 未指定 --refresh-token 时默认走 Device Code；仅当两者同时传入时显式拒绝冲突参数。
			if hasRT && useDevice {
				return errors.New("cannot specify both --refresh-token and --device")
			}

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			cfg, err := config.LoadOrBootstrap(*cfgPath, cleanTenant)
			if err != nil {
				return err
			}
			tCfg, ok := cfg.Tenants[cleanTenant]
			if !ok {
				avail := strings.Join(cfg.TenantNames(), ", ")
				return fmt.Errorf("tenant %q is not defined in config (available: %s); add it under \"tenants\" before running auth", cleanTenant, avail)
			}
			if tCfg.S3 != nil {
				return fmt.Errorf("tenant %q is an S3 tenant: configure accessKey/secretKey (or ${ENV_VAR}) in config; OAuth device auth is not needed", cleanTenant)
			}
			if tCfg.Baidu == nil {
				return fmt.Errorf("tenant %q does not use Baidu Netdisk and does not support OAuth auth", cleanTenant)
			}

			ts, err := store.NewTokenStore(cfg.TokenStorePath, store.WithLogger(log))
			if err != nil {
				return err
			}
			prov, err := baidu.NewProvider(cleanTenant, *tCfg.Baidu, ts, baidu.WithLogger(log))
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			storePath := ts.Path()
			return executeAuth(ctx, out, cleanTenant, prov, storePath, refreshToken)
		},
	}

	cmd.Flags().StringVarP(&tenant, "tenant", "t", "", "tenant name to authenticate (required)")
	cmd.Flags().StringVar(&refreshToken, "refresh-token", "", "seed refresh_token, exchange immediately and verify via uinfo")
	cmd.Flags().BoolVar(&useDevice, "device", false, "run OAuth2 device code flow (default when --refresh-token is omitted)")
	return cmd
}

// executeAuth 执行具体的 refresh_token 验活或 Device Code 浏览器授权展示与轮询，并在成功输出中明确标识租户。
func executeAuth(ctx context.Context, out io.Writer, tenant string, prov authProvider, storePath string, refreshToken string) error {
	cleanRT := strings.TrimSpace(refreshToken)
	if cleanRT != "" {
		tok, uinfo, err := prov.AuthWithRefreshToken(ctx, cleanRT)
		if err != nil {
			return err
		}
		exp := tok.ExpiresAt.Format("2006-01-02T15:04:05Z")
		fmt.Fprintf(out, "authenticated ok: tenant=%s uk=%d vip=%d expires=%s store=%s\n",
			tenant, uinfo.UK, uinfo.VIPType, exp, storePath)
		return nil
	}

	dc, err := prov.StartDeviceAuth(ctx)
	if err != nil {
		return err
	}
	prefillURL := buildDeviceVerifyURL(dc.VerificationURL, dc.UserCode)
	fmt.Fprintln(out, "Open this URL in your browser (e.g. on macOS) to authorize:")
	fmt.Fprintf(out, "  %s\n", prefillURL)
	fmt.Fprintf(out, "(Or visit %s and enter code: %s)\n", dc.VerificationURL, dc.UserCode)
	if dc.QRCodeURL != "" {
		fmt.Fprintf(out, "QR code URL: %s\n", dc.QRCodeURL)
	}
	fmt.Fprintln(out, "Waiting for authorization in browser...")

	tok, uinfo, err := prov.PollDeviceAuth(ctx, dc)
	if err != nil {
		return err
	}
	exp := tok.ExpiresAt.Format("2006-01-02T15:04:05Z")
	fmt.Fprintf(out, "device auth ok: tenant=%s uk=%d vip=%d expires=%s store=%s\n",
		tenant, uinfo.UK, uinfo.VIPType, exp, storePath)
	return nil
}

// buildDeviceVerifyURL 基于验证地址与用户码拼接预填查询参数，处理 ? 与 & 分隔以兼容跨终端浏览器直达授权页。
func buildDeviceVerifyURL(verificationURL, userCode string) string {
	trimmedURL := strings.TrimSpace(verificationURL)
	trimmedCode := strings.TrimSpace(userCode)
	if trimmedURL == "" || trimmedCode == "" {
		return trimmedURL
	}
	parsed, err := url.Parse(trimmedURL)
	if err == nil {
		q := parsed.Query()
		if parsed.Fragment != "" || q.Has("code") {
			q.Set("code", trimmedCode)
			parsed.RawQuery = q.Encode()
			return parsed.String()
		}
	}
	escapedCode := url.QueryEscape(trimmedCode)
	if !strings.Contains(trimmedURL, "?") {
		return trimmedURL + "?code=" + escapedCode
	}
	if strings.HasSuffix(trimmedURL, "?") || strings.HasSuffix(trimmedURL, "&") {
		return trimmedURL + "code=" + escapedCode
	}
	return trimmedURL + "&code=" + escapedCode
}

// newServeCmd 同时拉起多租户 WebDAV HTTP 网关与后台多目录实时/周期同步循环。
func newServeCmd(cfgPath *string, log *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Start WebDAV HTTP gateway and background directory syncer",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			deps, err := loadRuntimeDeps(ctx, *cfgPath, log, true)
			if err != nil {
				return err
			}

			multiFS, err := buildMultiTenantFS(deps.cfg, deps.providers, log)
			if err != nil {
				return err
			}
			davHandler := dav.NewMultiHandler(deps.cfg.Server.DavPrefix, multiFS, log)

			syncOpts := syncer.Options{
				Logger:     log,
				OnUploaded: multiFS.InvalidateCache,
			}
			syncEng, err := syncer.New(deps.cfg, deps.providers, deps.state, syncOpts)
			if err != nil {
				return err
			}

			// 将同步器进度快照与各租户熔断器状态注入 HTTP 服务，使 /status 无需额外 IPC 即可实时观测。
			statusOpt := server.WithStatusProvider(func() any {
				return statusResponse{
					StatusReport: syncEng.Status(),
					Providers:    collectProviderBreakers(deps.providers),
				}
			})
			srv, err := server.New(deps.cfg, davHandler, log, statusOpt)
			if err != nil {
				return err
			}
			log.Info("webdav gateway configured",
				"listen", deps.cfg.Server.Listen,
				"davPrefix", deps.cfg.Server.DavPrefix,
				"readOnly", deps.cfg.Server.ReadOnly,
				"ignoreAppleJunk", deps.cfg.Server.EffectiveIgnoreAppleJunk(),
				"dirCacheTTL", deps.cfg.Cache.EffectiveDirCacheTTL().String(),
				"readCacheMaxMB", deps.cfg.Cache.MaxSizeMB,
			)

			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			errCh := make(chan error, 2)
			var wg sync.WaitGroup

			wg.Add(1)
			go func() {
				defer wg.Done()
				if sErr := srv.ListenAndServe(runCtx); sErr != nil {
					cancel()
					errCh <- sErr
				}
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				if yErr := syncEng.Run(runCtx); yErr != nil {
					cancel()
					errCh <- yErr
				}
			}()

			wg.Wait()
			close(errCh)
			for runErr := range errCh {
				if runErr != nil && !errors.Is(runErr, context.Canceled) {
					log.Error("serve exited with error", "err", runErr)
					return runErr
				}
			}
			log.Info("omni-dav stopped gracefully")
			return nil
		},
	}
}

// buildMultiTenantFS 为配置中的每个租户构造独立 *dav.FS 并聚合为 MultiFS，保证挂载别名与列表缓存在租户间严格隔离。
func buildMultiTenantFS(cfg *config.Config, providers map[string]provider.StorageProvider, log *slog.Logger) (*dav.MultiFS, error) {
	readCache, err := dav.NewReadCache(cfg.Cache.Dir, cfg.Cache.MaxSizeMB, cfg.Cache.MaxFileSizeMB, log)
	if err != nil {
		return nil, err
	}
	dirCacheTTL := cfg.Cache.EffectiveDirCacheTTL()
	ignoreJunk := cfg.Server.EffectiveIgnoreAppleJunk()

	hostname := cfg.EffectiveHostname()
	tenantNames := cfg.TenantNames()
	tenantFSMap := make(map[string]*dav.FS, len(tenantNames))
	for _, tenant := range tenantNames {
		tCfg := cfg.Tenants[tenant]
		dirs := cfg.DirsForTenant(tenant)
		mounts := make([]dav.DirMount, 0, len(dirs))
		for _, d := range dirs {
			mounts = append(mounts, dav.DirMount{
				Name:       d.EffectiveName(),
				RemotePath: cfg.ResolveDirRemotePath(d),
			})
		}
		tfs, err := dav.NewTenantFS(
			tenant,
			providers[tenant],
			hostname,
			mounts,
			dav.WithLogger(log),
			dav.WithCacheTTL(dirCacheTTL),
			dav.WithReadCache(readCache),
			dav.WithReadOnly(cfg.Server.ReadOnly || tCfg.ReadOnly),
			dav.WithIgnoreAppleJunk(ignoreJunk),
		)
		if err != nil {
			return nil, err
		}
		tenantFSMap[tenant] = tfs
	}
	return dav.NewMultiFS(
		tenantFSMap,
		log,
		dav.WithMultiReadOnly(cfg.Server.ReadOnly),
		dav.WithMultiIgnoreAppleJunk(ignoreJunk),
	)
}

// newPushCmd 执行一次性增量推送，沿用 copy 语义不删除远端多余文件，支持按 --tenant 与目录选择器筛选。
func newPushCmd(cfgPath *string, log *slog.Logger) *cobra.Command {
	var dryRun bool
	var tenantFilter string

	cmd := &cobra.Command{
		Use:   "push [dir]",
		Short: "Run one-shot incremental push for all or specified directory",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			deps, err := loadRuntimeDeps(ctx, *cfgPath, log, true)
			if err != nil {
				return err
			}
			syncEng, err := syncer.New(deps.cfg, deps.providers, deps.state, syncer.Options{Logger: log})
			if err != nil {
				return err
			}

			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			sum, err := syncEng.Push(ctx, strings.TrimSpace(tenantFilter), selector, dryRun)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			for _, res := range sum.Results {
				fmt.Fprintf(out, "%s\t[%s/%s]\t%s\t->\t%s\t(%d bytes)\n",
					res.Action, res.Tenant, res.DirName, res.LocalPath, res.RemotePath, res.Size)
			}
			fmt.Fprintf(out, "summary: uploaded=%d skipped_unchanged=%d skipped_empty=%d dry_run=%v\n",
				sum.Uploaded, sum.SkippedUnchanged, sum.SkippedEmpty, sum.DryRun)
			return nil
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview pending uploads without modifying remote storage")
	cmd.Flags().StringVarP(&tenantFilter, "tenant", "t", "", "restrict push to a single tenant")
	return cmd
}

// newLsCmd 无参数时仅离线打印配置映射摘要；带参数时对比列举本地与远端文件，均支持 --tenant 过滤。
func newLsCmd(cfgPath *string, log *slog.Logger) *cobra.Command {
	var tenantFilter string

	cmd := &cobra.Command{
		Use:   "ls [dir]",
		Short: "List configured directories or compare local and remote files",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			cleanTenant := strings.TrimSpace(tenantFilter)
			if len(args) == 0 {
				cfg, err := config.Load(*cfgPath)
				if err != nil {
					return err
				}
				if cleanTenant != "" {
					if _, ok := cfg.Tenants[cleanTenant]; !ok {
						avail := strings.Join(cfg.TenantNames(), ", ")
						return fmt.Errorf("ls: unknown tenant %q (available: %s)", cleanTenant, avail)
					}
				}
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "TENANT\tNAME\tLOCAL\tREMOTE\tPLUGINS\tWATCH\tINTERVAL")
				for _, d := range cfg.Dirs {
					if cleanTenant != "" && d.Tenant != cleanTenant {
						continue
					}
					plugins := strings.Join(d.Plugins, ",")
					if plugins == "" {
						plugins = "-"
					}
					remote := cfg.ResolveDirRemotePath(d)
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%v\t%s\n",
						d.Tenant, d.EffectiveName(), d.LocalPath, remote, plugins, d.EffectiveWatch(), d.Interval)
				}
				return tw.Flush()
			}

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			deps, err := loadRuntimeDeps(ctx, *cfgPath, log, false)
			if err != nil {
				return err
			}
			syncEng, err := syncer.New(deps.cfg, deps.providers, deps.state, syncer.Options{Logger: log})
			if err != nil {
				return err
			}

			listings, err := syncEng.ListPair(ctx, cleanTenant, args[0])
			if err != nil {
				return err
			}
			for _, l := range listings {
				fmt.Fprintf(out, "[%s/%s] local=%s remote=%s\n", l.Tenant, l.DirName, l.LocalRoot, l.RemoteRoot)
				fmt.Fprintf(out, "  local files (%d):\n", len(l.LocalFiles))
				for _, lf := range l.LocalFiles {
					fmt.Fprintf(out, "    %s\t%d\t->\t%s\n", lf.RelPath, lf.Size, lf.RemotePath)
				}
				fmt.Fprintf(out, "  remote files (%d):\n", len(l.RemoteFiles))
				for _, rf := range l.RemoteFiles {
					fmt.Fprintf(out, "    %s\t%d\n", rf.Path, rf.Size)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&tenantFilter, "tenant", "t", "", "restrict listing to a single tenant")
	return cmd
}

// newCheckCmd 对比本地文件与云端/state.json 差异，存在缺失或修改时返回非零退出码以便脚本感知。
func newCheckCmd(cfgPath *string, log *slog.Logger) *cobra.Command {
	var tenantFilter string

	cmd := &cobra.Command{
		Use:   "check [dir]",
		Short: "Compare local files against remote storage and state index",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			deps, err := loadRuntimeDeps(ctx, *cfgPath, log, false)
			if err != nil {
				return err
			}
			syncEng, err := syncer.New(deps.cfg, deps.providers, deps.state, syncer.Options{Logger: log})
			if err != nil {
				return err
			}

			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			items, err := syncEng.Check(ctx, strings.TrimSpace(tenantFilter), selector)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "TENANT\tDIR\tSTATUS\tREL_PATH\tLOCAL_SIZE\tREMOTE_SIZE\tREMOTE_PATH")
			counts := make(map[syncer.CheckStatus]int)
			for _, it := range items {
				counts[it.Status]++
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
					it.Tenant, it.DirName, it.Status, it.RelPath, it.LocalSize, it.RemoteSize, it.RemotePath)
			}
			if err := tw.Flush(); err != nil {
				return err
			}

			fmt.Fprintf(out, "summary: synced=%d missing=%d modified=%d empty_skipped=%d remote_only=%d\n",
				counts[syncer.StatusSynced],
				counts[syncer.StatusMissing],
				counts[syncer.StatusModified],
				counts[syncer.StatusEmptySkipped],
				counts[syncer.StatusRemoteOnly],
			)
			if counts[syncer.StatusMissing] > 0 || counts[syncer.StatusModified] > 0 {
				return fmt.Errorf("check found %d missing and %d modified item(s)",
					counts[syncer.StatusMissing], counts[syncer.StatusModified])
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&tenantFilter, "tenant", "t", "", "restrict check to a single tenant")
	return cmd
}
