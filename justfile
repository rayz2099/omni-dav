set shell := ["bash", "-euo", "pipefail", "-c"]

# 清掉可能从外部 shell 继承的 GOROOT，确保使用 mise 管理的 Go 工具链
go := "env -u GOROOT mise exec -- go"

default:
    @just --list

# 清理本地构建产物
clean:
    rm -rf bin

# 运行全量竞态测试
test:
    {{go}} test -race ./...

# 先跑快速单测再编译 bin/omni-dav
build:
    mkdir -p bin
    {{go}} test -short ./...
    {{go}} build -trimpath -ldflags="-s -w" -o bin/omni-dav ./cmd/omni-dav

# 交叉编译 Windows amd64 可执行文件
build-windows:
    mkdir -p bin
    GOOS=windows GOARCH=amd64 {{go}} build -trimpath -ldflags="-s -w" -o bin/omni-dav-windows-amd64.exe ./cmd/omni-dav

# 交叉编译 Windows arm64 可执行文件
build-windows-arm64:
    mkdir -p bin
    GOOS=windows GOARCH=arm64 {{go}} build -trimpath -ldflags="-s -w" -o bin/omni-dav-windows-arm64.exe ./cmd/omni-dav

# 编译并安装到 ~/.local/bin；在 macOS 上同步部署 LaunchAgent 自启动配置
install: build
    mkdir -p "$HOME/.local/bin"
    install -m 0755 bin/omni-dav "$HOME/.local/bin/omni-dav"
    install -m 0755 deploy/macos/omni-dav-mount.sh "$HOME/.local/bin/omni-dav-mount"
    "$HOME/.local/bin/omni-dav" --help >/dev/null
    @if [[ "$(uname -s)" == "Darwin" ]]; then just install-service; fi

# 安装或重载 macOS LaunchAgent（omni-dav 网关自启动 + 登录后自动只读挂载）
install-service:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ "$(uname -s)" != "Darwin" ]]; then
      echo "install-service is macOS-only, skipping"
      exit 0
    fi

    la_dir="$HOME/Library/LaunchAgents"
    log_dir="$HOME/Library/Logs/omni-dav"
    mkdir -p "$la_dir" "$log_dir"

    # 复制而非软链：launchd 对指向仓库的符号链接 plist 支持不稳定
    for label in com.linran.omni-dav com.linran.omni-dav-mount; do
      sed "s|__HOME__|${HOME}|g" "deploy/macos/${label}.plist.tmpl" > "${la_dir}/${label}.plist"
      chmod 0644 "${la_dir}/${label}.plist"
    done

    cfg_file="$HOME/.config/omni-dav/config.json"
    if [[ ! -f "$cfg_file" ]]; then
      echo "rendered LaunchAgents into ${la_dir}, skipped launchctl bootstrap because ${cfg_file} does not exist yet."
      echo "next steps:"
      echo "  1. create ${cfg_file} (see docs/macos-mount.md)"
      echo "  2. run: ~/.local/bin/omni-dav auth --tenant main"
      echo "  3. run: just install-service"
      exit 0
    fi

    uid="$(id -u)"
    for label in com.linran.omni-dav com.linran.omni-dav-mount; do
      plist="${la_dir}/${label}.plist"
      if launchctl print "gui/${uid}/${label}" >/dev/null 2>&1; then
        launchctl bootout "gui/${uid}" "$plist" >/dev/null 2>&1 || true
      fi
      launchctl bootstrap "gui/${uid}" "$plist"
      echo "bootstrapped ${label}"
    done

# 卸载挂载并移除 macOS LaunchAgent
uninstall-service:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ "$(uname -s)" != "Darwin" ]]; then
      echo "uninstall-service is macOS-only, skipping"
      exit 0
    fi

    umount "$HOME/mnt/omni-dav" 2>/dev/null || true
    uid="$(id -u)"
    for label in com.linran.omni-dav-mount com.linran.omni-dav; do
      plist="$HOME/Library/LaunchAgents/${label}.plist"
      launchctl bootout "gui/${uid}" "$plist" >/dev/null 2>&1 || true
      rm -f "$plist"
      echo "removed ${label}"
    done

# 手动触发一次只读 WebDAV 挂载
mount:
    @if [[ "$(uname -s)" != "Darwin" ]]; then echo "mount helper is macOS-only" >&2; exit 1; fi
    "$HOME/.local/bin/omni-dav-mount"

# 卸载本地 WebDAV 挂载点
unmount:
    @if [[ "$(uname -s)" != "Darwin" ]]; then echo "unmount helper is macOS-only" >&2; exit 1; fi
    umount "$HOME/mnt/omni-dav"

# 查看 macOS LaunchAgent、网关健康状态与挂载点状态
service-status:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ "$(uname -s)" != "Darwin" ]]; then
      echo "service-status is macOS-only" >&2
      exit 1
    fi

    uid="$(id -u)"
    for label in com.linran.omni-dav com.linran.omni-dav-mount; do
      if launchctl print "gui/${uid}/${label}" >/dev/null 2>&1; then
        echo "agent ${label}: loaded"
      else
        echo "agent ${label}: not loaded"
      fi
    done

    if resp="$(curl -fsS --max-time 2 http://127.0.0.1:18080/healthz 2>/dev/null)"; then
      echo "healthz: ${resp}"
    else
      echo "healthz: unreachable"
    fi

    mount_dir="$HOME/mnt/omni-dav"
    if mount | grep -Fq " on ${mount_dir} ("; then
      echo "mount ${mount_dir}: mounted"
    else
      echo "mount ${mount_dir}: not mounted"
    fi
