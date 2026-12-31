package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
	"omni-dav/internal/syncer"
)

const statusWatchInterval = 2 * time.Second

// statusResponse 扩展 syncer.StatusReport，在保持原有 JSON 字段 100% 向后兼容的前提下，
// 可选携带各租户后端存储熔断器实时状态（providers 字段为空时自动省略）。
type statusResponse struct {
	syncer.StatusReport
	Providers map[string]provider.BreakerStatus `json:"providers,omitempty"`
}

// newStatusCmd 向运行中的 omni-dav 守护进程查询实时同步进度，支持按租户/目录筛选、JSON 输出与周期刷新。
func newStatusCmd(cfgPath *string) *cobra.Command {
	var watch bool
	var jsonOut bool
	var tenantFilter string

	cmd := &cobra.Command{
		Use:   "status [dir]",
		Short: "Show real-time sync progress from running omni-dav server",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			endpoint, err := resolveStatusURL(cfg.Server.Listen)
			if err != nil {
				return err
			}

			dirFilter := ""
			if len(args) == 1 {
				dirFilter = strings.TrimSpace(args[0])
			}

			baseCtx := cmd.Context()
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(baseCtx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			client := &http.Client{Timeout: 5 * time.Second}
			opt := statusRunOptions{
				endpoint:     endpoint,
				username:     cfg.Server.Username,
				password:     cfg.Server.Password,
				tenantFilter: strings.TrimSpace(tenantFilter),
				dirFilter:    dirFilter,
				watch:        watch,
				interval:     statusWatchInterval,
				jsonOut:      jsonOut,
				out:          cmd.OutOrStdout(),
			}
			return executeStatusLoop(ctx, client, opt)
		},
	}

	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "poll status every 2 seconds until interrupted")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "output raw status JSON")
	cmd.Flags().StringVarP(&tenantFilter, "tenant", "t", "", "filter status by tenant name")
	return cmd
}

type statusRunOptions struct {
	endpoint     string
	username     string
	password     string
	tenantFilter string
	dirFilter    string
	watch        bool
	interval     time.Duration
	jsonOut      bool
	out          io.Writer
}

// resolveStatusURL 将服务端监听地址转换为本地可访问的 HTTP /status URL，把通配监听主机规范化为 127.0.0.1。
func resolveStatusURL(listen string) (string, error) {
	raw := strings.TrimSpace(listen)
	if raw == "" {
		return "", fmt.Errorf("status: server.listen is empty")
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "", fmt.Errorf("status: invalid server.listen %q: %w", raw, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("status: server.listen %q missing port", raw)
	}
	// 通配地址仅用于服务端 bind，客户端直接请求需替换为环回地址，而显式指定的业务 IP 则原样保留。
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		host = "127.0.0.1"
	}
	target := net.JoinHostPort(host, port)
	return "http://" + target + "/status", nil
}

func executeStatusLoop(ctx context.Context, client *http.Client, opt statusRunOptions) error {
	if err := pollAndRenderStatus(ctx, client, opt, false); err != nil {
		return err
	}
	if !opt.watch {
		return nil
	}

	interval := opt.interval
	if interval <= 0 {
		interval = statusWatchInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := pollAndRenderStatus(ctx, client, opt, true); err != nil {
				return err
			}
		}
	}
}

func pollAndRenderStatus(ctx context.Context, client *http.Client, opt statusRunOptions, repeat bool) error {
	rep, err := fetchStatusReport(ctx, client, opt.endpoint, opt.username, opt.password)
	if err != nil {
		return err
	}
	if opt.tenantFilter != "" || opt.dirFilter != "" {
		rep, err = filterStatusReport(rep, opt.tenantFilter, opt.dirFilter)
		if err != nil {
			return err
		}
	}
	if opt.jsonOut {
		enc := json.NewEncoder(opt.out)
		if !opt.watch {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(rep)
	}
	if repeat {
		ts := time.Now().Format("15:04:05")
		if _, err := fmt.Fprintf(opt.out, "\n--- %s ---\n", ts); err != nil {
			return err
		}
	}
	return renderStatusText(opt.out, rep)
}

func fetchStatusReport(ctx context.Context, client *http.Client, endpoint, username, password string) (statusResponse, error) {
	var rep statusResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return rep, fmt.Errorf("status: build request: %w", err)
	}
	if username != "" {
		req.SetBasicAuth(username, password)
	}

	resp, err := client.Do(req)
	if err != nil {
		return rep, fmt.Errorf("status: request %s failed (is 'omni-dav serve' running?): %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return rep, fmt.Errorf("status: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		return rep, fmt.Errorf("status: %s returned HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	if err := json.Unmarshal(body, &rep); err != nil {
		return rep, fmt.Errorf("status: decode response JSON: %w", err)
	}
	return rep, nil
}

// filterStatusReport 按 --tenant 与目录选择器（支持 <tenant>/<dir> 或无歧义裸 <dir>）过滤状态报告；
// 当裸目录名在多个租户间重复或选择器与 --tenant 冲突时显式报错，禁止静默返回首个匹配项。
func filterStatusReport(rep statusResponse, tenantFilter, dirFilter string) (statusResponse, error) {
	tenant := strings.TrimSpace(tenantFilter)
	dirName := strings.TrimSpace(dirFilter)

	if strings.Contains(dirName, "/") {
		parts := strings.SplitN(dirName, "/", 2)
		selTenant := strings.TrimSpace(parts[0])
		selDir := strings.TrimSpace(parts[1])
		if selTenant == "" || selDir == "" || strings.Contains(selDir, "/") {
			return rep, fmt.Errorf("status: invalid selector %q (expected <dir> or <tenant>/<dir>)", dirFilter)
		}
		if tenant != "" && tenant != selTenant {
			return rep, fmt.Errorf("status: --tenant %q conflicts with selector %q", tenant, dirFilter)
		}
		tenant = selTenant
		dirName = selDir
	}

	if tenant != "" {
		known := false
		for _, t := range rep.Tenants {
			if t == tenant {
				known = true
				break
			}
		}
		if _, ok := rep.Providers[tenant]; ok {
			known = true
		}
		filtered := make([]syncer.DirProgress, 0, len(rep.Dirs))
		for _, dp := range rep.Dirs {
			if dp.Tenant == tenant {
				known = true
				filtered = append(filtered, dp)
			}
		}
		if !known {
			return rep, fmt.Errorf("status: tenant %q not found", tenant)
		}
		rep.Tenants = []string{tenant}
		rep.Dirs = filtered
		if len(rep.Providers) > 0 {
			if bs, ok := rep.Providers[tenant]; ok {
				rep.Providers = map[string]provider.BreakerStatus{tenant: bs}
			} else {
				rep.Providers = nil
			}
		}
	}

	if dirName == "" {
		return rep, nil
	}

	matched := make([]syncer.DirProgress, 0, len(rep.Dirs))
	for _, dp := range rep.Dirs {
		if dp.Name == dirName {
			matched = append(matched, dp)
		}
	}
	if len(matched) == 0 {
		if tenant != "" {
			return rep, fmt.Errorf("status: directory %q not found in tenant %q", dirName, tenant)
		}
		return rep, fmt.Errorf("status: directory %q not found", dirName)
	}
	if len(matched) > 1 {
		ambTenants := make([]string, 0, len(matched))
		for _, dp := range matched {
			ambTenants = append(ambTenants, dp.Tenant)
		}
		return rep, fmt.Errorf("status: directory %q is ambiguous across tenants (%s); specify --tenant <name> or <tenant>/%s",
			dirName, strings.Join(ambTenants, ", "), dirName)
	}

	rep.Dirs = matched
	return rep, nil
}

func renderStatusText(w io.Writer, rep statusResponse) error {
	uptime := formatSeconds(rep.UptimeSeconds)
	tenantsLabel := "-"
	if len(rep.Tenants) > 0 {
		tenantsLabel = strings.Join(rep.Tenants, ",")
	}
	_, err := fmt.Fprintf(w, "Hostname: %s  Tenants: %s  Uptime: %s  Queue: %d\n",
		rep.Hostname, tenantsLabel, uptime, rep.QueueLength)
	if err != nil {
		return err
	}
	if len(rep.Providers) > 0 {
		if err := renderProviderBreakers(w, rep.Providers); err != nil {
			return err
		}
	}
	if len(rep.Dirs) == 0 {
		_, err = fmt.Fprintln(w, "No sync directories configured.")
		return err
	}

	for _, dp := range rep.Dirs {
		dirLabel := dp.Name
		if dp.Tenant != "" {
			dirLabel = dp.Tenant + "/" + dp.Name
		}
		_, err = fmt.Fprintf(
			w,
			"\n[%s] state=%s  local=%s -> remote=%s  watch=%t interval=%s\n",
			dirLabel, dp.State, dp.LocalPath, dp.RemotePath, dp.Watch, dp.Interval,
		)
		if err != nil {
			return err
		}

		syncedHuman := formatBytes(dp.SyncedBytes)
		totalHuman := formatBytes(dp.TotalBytes)
		pendHuman := formatBytes(dp.PendingBytes)
		_, err = fmt.Fprintf(
			w,
			"  Files: %d/%d (%.2f%%)  Bytes: %s / %s (%.2f%%)  Pending: %d files (%s)\n",
			dp.SyncedFiles, dp.TotalFiles, dp.PercentFiles, syncedHuman, totalHuman, dp.PercentBytes,
			dp.PendingFiles, pendHuman,
		)
		if err != nil {
			return err
		}

		speedMiB := dp.SpeedBytesPerSec / (1024 * 1024)
		etaHuman := "-"
		if dp.ETASeconds > 0 {
			etaHuman = formatSeconds(dp.ETASeconds)
		}
		upHuman := formatBytes(dp.SessionUploadedBytes)
		_, err = fmt.Fprintf(
			w,
			"  Session: uploaded=%d (%s)  failed=%d  speed=%.2f MiB/s  eta=%s\n",
			dp.SessionUploadedFiles, upHuman, dp.FailedFiles, speedMiB, etaHuman,
		)
		if err != nil {
			return err
		}

		if dp.CurrentFile != "" {
			curHuman := formatBytes(dp.CurrentFileSize)
			_, err = fmt.Fprintf(w, "  Current: %s (%s)\n", dp.CurrentFile, curHuman)
			if err != nil {
				return err
			}
		}
		if dp.LastSyncedFile != "" {
			ts := ""
			if !dp.LastSyncedAt.IsZero() {
				ts = " @ " + dp.LastSyncedAt.Local().Format(time.RFC3339)
			}
			_, err = fmt.Fprintf(w, "  Last: %s%s\n", dp.LastSyncedFile, ts)
			if err != nil {
				return err
			}
		}
		if dp.LastError != "" {
			_, err = fmt.Fprintf(w, "  Error: %s\n", dp.LastError)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// renderProviderBreakers 以对齐表格展示各租户后端熔断器状态，便于快速定位内网离线或冷却中的挂载源。
func renderProviderBreakers(w io.Writer, providers map[string]provider.BreakerStatus) error {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)

	if _, err := fmt.Fprintln(w, "\nProviders:"); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "  TENANT\tSTATE\tFAILURES\tRETRY_AFTER\tLAST_ERROR"); err != nil {
		return err
	}
	for _, name := range names {
		bs := providers[name]
		state := string(bs.State)
		if state == "" {
			state = "-"
		}
		retryAfter := "-"
		if bs.RetryAfterSeconds > 0 {
			retryAfter = fmt.Sprintf("%ds", bs.RetryAfterSeconds)
		}
		lastErr := "-"
		if bs.LastError != "" {
			lastErr = bs.LastError
		}
		if _, err := fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\t%s\n",
			name, state, bs.ConsecutiveFailures, retryAfter, lastErr); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatSeconds(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	d := time.Duration(sec) * time.Second
	return d.String()
}

func formatBytes(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	val := float64(b) / 1024.0
	idx := 0
	for val >= 1024.0 && idx < len(units)-1 {
		val /= 1024.0
		idx++
	}
	return fmt.Sprintf("%.2f %s", val, units[idx])
}
