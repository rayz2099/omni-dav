# macOS 原生 WebDAV 挂载指南（无需 rclone / macFUSE）

本文档说明如何在 macOS 本机运行 `omni-dav` 网关，并通过 macOS 原生 WebDAV 客户端（`mount_webdav` 或 Finder `Cmd+K`）直接挂载百度网盘，同时利用本地磁盘读缓存（`cache`）避免 Finder 浏览照片/生成 QuickLook 缩略图时反复回源。

## 1. 构建与安装

在仓库根目录执行 `just install`（使用 `mise` 管理的 Go 编译并安装到 `~/.local/bin/omni-dav` 与 `~/.local/bin/omni-dav-mount`，同时渲染 macOS `LaunchAgent` 自启动配置）：

```bash
just install
```

> 若仅需编译本地二进制到 `./bin/omni-dav`，可执行 `just build`。

## 2. 配置 `~/.config/omni-dav/config.json`

需要注意两个与 Linux 不同的关键点：

1. **监听地址**：macOS 的 `lo0` 默认只有 `127.0.0.1`（没有 `127.0.0.2`），因此 `server.listen` 必须显式配置为 `"127.0.0.1:18080"`。
2. **只读与缓存**：建议开启 `"readOnly": true`、`"ignoreAppleJunk": true`（默认开启）并配置本地磁盘读缓存 `cache`（仅对不超过 `maxFileSizeMB` 的照片/小文件落盘缓存，大文件自动直连流式读取）。

最小推荐配置（纯只读浏览，不开启目录同步 `dirs: []`）：

```jsonc
{
  "server": {
    "listen": "127.0.0.1:18080",
    "davPrefix": "/dav",
    "readOnly": true,
    "ignoreAppleJunk": true,
  },
  "cache": {
    "dir": "$HOME/.cache/omni-dav/read-cache",
    "maxSizeMB": 2048,
    "maxFileSizeMB": 64,
    "dirCacheTTL": "60s",
  },
  "tokenStorePath": "$HOME/.local/share/omni-dav/tokens.json",
  "statePath": "$HOME/.local/share/omni-dav/state.json",
  "tenants": {
    "main": {
      "baidu": {
        "remoteRoot": "/dav",
        "useOnlineAPI": false,
      },
    },
  },
  "dirs": [],
}
```

设置配置文件权限：

```bash
chmod 700 ~/.config/omni-dav
chmod 600 ~/.config/omni-dav/config.json
```

## 3. 独立完成 OAuth 授权

**禁止直接拷贝其他主机（如 `skye`）的 `tokens.json`**。百度 OAuth2 `refresh_token` 采用单次轮换机制，多台机器共用同一份 `refresh_token` 会导致其中一台刷新后另一台立即失效。请在 macOS 本机独立执行一次授权：

```bash
~/.local/bin/omni-dav auth --tenant main
```

按终端提示在浏览器打开授权链接确认后，`tokens.json` 会单独落盘保存 macOS 本机的令牌。

## 4. 启动网关与挂载到 Finder

### 前台验证启动

```bash
~/.local/bin/omni-dav serve
```

另开终端确认健康检查正常：

```bash
curl -fsS http://127.0.0.1:18080/healthz
```

### 手动挂载与卸载

为了让 Finder 左侧「位置（Locations）」显示为 `omni-dav` 而非 `127.0.0.1`，需在本机 `/etc/hosts` 添加本地解析：

```bash
echo '127.0.0.1 omni-dav' | sudo tee -a /etc/hosts
```

使用 `just mount`（底层调用 `~/.local/bin/omni-dav-mount`，等待 `/healthz` 就绪后以 `rdonly` 模式挂载到 `~/mnt/omni-dav`）：

```bash
just mount
```

卸载：

```bash
just unmount
```

也可以直接在 Finder 按 `Cmd + K`（连接服务器），输入：

```text
http://omni-dav:18080/dav
```

> 提示：若在 Finder 弹出认证窗口且未配置 `server.username`/`password`，选择"客人（Guest）"连接即可。

## 5. 自启动与后台服务管理（LaunchAgent）

仓库在 `deploy/macos/` 下提供了两份 `LaunchAgent` 模板，由 `just install` / `just install-service` 自动渲染并复制到 `~/Library/LaunchAgents/`：

- `com.linran.omni-dav`：开机/登录后常驻启动 `omni-dav serve`（日志输出至 `~/Library/Logs/omni-dav/serve.log`）。
- `com.linran.omni-dav-mount`：登录后等待 `http://127.0.0.1:18080/healthz` 就绪，自动执行只读挂载到 `~/mnt/omni-dav`（日志输出至 `~/Library/Logs/omni-dav/mount.log`）。

首次配置并完成 `omni-dav auth --tenant main` 后，执行以下指令激活或重载自启动服务：

```bash
just install-service   # 渲染并加载/重载 LaunchAgent
just service-status    # 查看 LaunchAgent、/healthz 与挂载点状态
just uninstall-service # 卸载挂载并移除 LaunchAgent
```
