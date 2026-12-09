# Windows 原生 WebDAV 挂载指南（无需 rclone）

本文档说明如何在 Windows 10/11 本机运行 `omni-dav`，并通过系统自带的 `WebClient`（WebDAV Mini-Redirector）直接挂载为网络盘符（如 `Z:`），配合本地磁盘读缓存加速照片与文件浏览。

## 1. 获取 `omni-dav.exe`

### 方式 A：在 macOS/Linux 上交叉编译（推荐）

在仓库根目录执行：

```bash
just build-windows
```

生成产物为 `bin/omni-dav-windows-amd64.exe`，复制到 Windows 的 `%USERPROFILE%\.local\bin\omni-dav.exe`。

### 方式 B：在 Windows 本机直接编译

```powershell
New-Item -ItemType Directory -Force -Path "$env:USERPROFILE\.local\bin" | Out-Null
go build -trimpath -ldflags="-s -w" -o "$env:USERPROFILE\.local\bin\omni-dav.exe" ./cmd/omni-dav
```

## 2. 配置 `%USERPROFILE%\.config\omni-dav\config.json`

`config.go` 中的 `$HOME` 路径会自动展开为 `%USERPROFILE%`。最小推荐只读配置（`dirs: []`）：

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
        "tpsLimit": 6,
      },
    },
  },
  "dirs": [],
}
```

> 说明：`ignoreAppleJunk` 同时会拦截 Windows 资源管理器探测的 `desktop.ini` 与 `Thumbs.db`（不区分大小写）。

## 3. 独立完成 OAuth 授权

**禁止直接拷贝 `skye` 或 macOS 的 `tokens.json`**。百度 OAuth2 `refresh_token` 采用单次轮换机制，多机共用同一份令牌会导致互刷失效。请在 Windows 本机独立授权：

```powershell
& "$env:USERPROFILE\.local\bin\omni-dav.exe" auth --tenant main
```

## 4. Windows `WebClient` 系统前置配置（必看 3 个坑）

Windows 10/11 原生 WebDAV 依赖系统服务 `WebClient`，使用前需以**管理员身份打开 PowerShell** 一次性配置前两项：

1. **开启 `WebClient` 自动启动**（默认是手动，重启后不会自启导致映射失败）：

   ```powershell
   Set-Service WebClient -StartupType Automatic
   Start-Service WebClient
   ```

2. **调大单文件读取上限**（系统默认限制 ~47.6MB，读超过 50MB 的文件会报 `0x800700DF`；改为 `0xffffffff` 即 4GB 上限）：

   ```powershell
   Set-ItemProperty -Path "HKLM:\SYSTEM\CurrentControlSet\Services\WebClient\Parameters" -Name "FileSizeLimitInBytes" -Value 0xffffffff -Type DWord
   Restart-Service WebClient
   ```

3. **HTTP 匿名与可选自定义域名**：
   - 本地回环不配置 `server.username`/`password`（匿名访问）时，Windows 默认允许直连 `http://127.0.0.1:18080/dav`，无需修改 `BasicAuthLevel`。
   - 若希望资源管理器里显示友好主机名而非 `127.0.0.1`，可在 `C:\Windows\System32\drivers\etc\hosts` 添加 `127.0.0.1 omni-dav`，挂载时传入 `OMNI_DAV_URL=http://omni-dav:18080/dav`。

## 5. 开机自启动与自动挂载（任务计划程序）

仓库在 `deploy/windows/` 下提供了现成脚本（普通用户权限即可运行，隐藏窗口后台执行，无需管理员权限）：

- [omni-dav-mount.ps1](../deploy/windows/omni-dav-mount.ps1)：轮询 `/healthz` 就绪后执行 `net use Z: http://127.0.0.1:18080/dav /persistent:no`。
- [install-task.ps1](../deploy/windows/install-task.ps1)：注册 `omni-dav`（登录自启 + 异常退出自动重启）与 `omni-dav-mount`（登录后延迟 5 秒自动映射 `Z:` 盘）两个计划任务。
- [uninstall-task.ps1](../deploy/windows/uninstall-task.ps1)：断开 `Z:` 盘并清理这两个计划任务。

在仓库根目录执行安装（需已放置 `%USERPROFILE%\.local\bin\omni-dav.exe`）：

```powershell
powershell -ExecutionPolicy Bypass -File .\deploy\windows\install-task.ps1
```

验证与卸载：

```powershell
# 查看健康检查
Invoke-RestMethod http://127.0.0.1:18080/healthz

# 手动挂载（支持覆盖盘符或地址）
powershell -ExecutionPolicy Bypass -File "$env:USERPROFILE\.local\bin\omni-dav-mount.ps1" -Drive Z:

# 卸载挂载与计划任务
powershell -ExecutionPolicy Bypass -File .\deploy\windows\uninstall-task.ps1
```
