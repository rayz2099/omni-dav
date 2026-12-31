# Windows 原生 WebDAV 挂载指南（无需 rclone）

本文档说明如何在 Windows 10/11 本机运行 `omni-dav`，并通过系统自带的 `WebClient`（WebDAV Mini-Redirector）直接挂载为网络盘符（如 `Z:`），同时支持百度网盘与多租户 S3/MinIO 挂载，并配合本地磁盘读缓存加速照片与文件浏览。

## 1. 获取 `omni-dav.exe`

### 方式 A：在 macOS/Linux 上交叉编译（推荐）

在仓库根目录执行：

```bash
# Windows x86_64（主流 PC / 笔记本）
just build-windows

# Windows ARM64（Surface Pro ARM / Parallels ARM64 等）
just build-windows-arm64
```

对应生成产物为 `bin/omni-dav-windows-amd64.exe` 与 `bin/omni-dav-windows-arm64.exe`，按本机架构复制到 Windows 的 `%USERPROFILE%\.local\bin\omni-dav.exe`。

### 方式 B：在 Windows 本机直接编译

```powershell
New-Item -ItemType Directory -Force -Path "$env:USERPROFILE\.local\bin" | Out-Null
go build -trimpath -ldflags="-s -w" -o "$env:USERPROFILE\.local\bin\omni-dav.exe" ./cmd/omni-dav
```

## 2. 配置 `%USERPROFILE%\.config\omni-dav\config.json`

### 2.1 跨平台路径展开规则

`omni-dav` 会自动展开配置中的用户主目录占位符，在 Windows 上以下写法均等价于当前用户的 `%USERPROFILE%`：

- `$HOME` / `${HOME}`（推荐，可直接与 macOS/Linux 共用同一份配置模板）
- `~` / `~/...` / `~\...`
- `%USERPROFILE%` / `%USERPROFILE%\...`

默认配置路径为 `%USERPROFILE%\.config\omni-dav\config.json`。

### 2.2 多租户配置示例（百度网盘 + 公网 S3 + 内网 MinIO）

挂载到 `Z:` 盘后，多租户会自然呈现为独立一级目录：

- `Z:\main\` -> 百度网盘
- `Z:\s3-public\` -> 公网 S3/R2/OSS（单桶或子目录模式）
- `Z:\s3-office\` -> 公司/家庭内网 MinIO（未指定 `bucket` 时直接列出所有 Bucket）

```jsonc
{
  "server": {
    "listen": "127.0.0.1:18080",
    "davPrefix": "/dav",
    "readOnly": true,
    "ignoreAppleJunk": true
  },
  "cache": {
    "dir": "$HOME/.cache/omni-dav/read-cache",
    "maxSizeMB": 2048,
    "maxFileSizeMB": 64,
    "dirCacheTTL": "60s"
  },
  "tokenStorePath": "$HOME/.local/share/omni-dav/tokens.json",
  "statePath": "$HOME/.local/share/omni-dav/state.json",
  "tenants": {
    "main": {
      "baidu": {
        "remoteRoot": "/dav",
        "useOnlineAPI": false,
        "tpsLimit": 6
      }
    },
    "s3-public": {
      "readOnly": true,
      "s3": {
        "endpoint": "https://s3.amazonaws.com",
        "region": "us-east-1",
        "bucket": "my-archive-bucket",
        "prefix": "photos",
        "accessKey": "${OMNI_S3_PUBLIC_AK}",
        "secretKey": "${OMNI_S3_PUBLIC_SK}"
      }
    },
    "s3-office": {
      "readOnly": true,
      "s3": {
        "endpoint": "http://192.168.10.20:9000",
        "pathStyle": true,
        "accessKey": "${OMNI_S3_OFFICE_AK}",
        "secretKey": "${OMNI_S3_OFFICE_SK}",
        "connectTimeout": "3s",
        "responseHeaderTimeout": "15s",
        "cooldownInitial": "30s",
        "cooldownMax": "5m",
        "failureThreshold": 1
      }
    }
  },
  "dirs": []
}
```

> 说明：
> - `ignoreAppleJunk` 同时会拦截 Windows 资源管理器探测的 `desktop.ini` 与 `Thumbs.db`（不区分大小写）。
> - 若全局 `server.readOnly` 为 `false`，仍可为单个租户单独设置 `"readOnly": true` 保护重要存储桶。
> - 更多 S3 字段与调优细节请参考 [docs/providers/s3.md](./providers/s3.md)。

### 2.3 配置 S3 环境变量密钥（`${ENV_VAR}`）

推荐在 `config.json` 中使用 `${ENV_VAR}` 引用 AK/SK，避免明文密钥落盘。若引用的环境变量未设置或为空，`omni-dav` 会在启动校验阶段直接报错退出（不静默降级）。

在 PowerShell 中写入**当前用户级环境变量**（登录计划任务会自动继承）：

```powershell
[Environment]::SetEnvironmentVariable("OMNI_S3_OFFICE_AK", "your-access-key", "User")
[Environment]::SetEnvironmentVariable("OMNI_S3_OFFICE_SK", "your-secret-key", "User")
```

> 设置后需重新打开终端（或注销重登 / 重启计划任务）使新进程读到更新后的环境变量。

## 3. 认证说明

- **S3 / MinIO 租户**：直接通过配置中的 `accessKey` / `secretKey` 鉴权，**无需**执行 `omni-dav auth`。
- **百度网盘租户**：**禁止直接拷贝其他机器（如 Linux 服务器或 macOS）的 `tokens.json`**。百度 OAuth2 `refresh_token` 采用单次轮换机制，多机共用同一份令牌会导致互刷失效。请在 Windows 本机独立授权：

```powershell
& "$env:USERPROFILE\.local\bin\omni-dav.exe" auth --tenant main
```

## 4. Windows `WebClient` 系统前置配置（必看 3 个坑）

Windows 10/11 原生 WebDAV 依赖系统服务 `WebClient`，使用前需以**管理员身份打开 PowerShell** 一次性配置前两项：

1. **开启 `WebClient` 自动启动**（默认是手动，重启后不会自启导致 `net use` 报 `System error 67`）：

   ```powershell
   Set-Service WebClient -StartupType Automatic
   Start-Service WebClient
   ```

2. **调大单文件读取上限（注意 4GB 硬上限）**：
   系统默认限制约 `47.6MB`（50,000,000 字节），读取超过该大小的文件会报 `0x800700DF`。将注册表项改为 `0xffffffff`（4,294,967,295 字节，约 **4GB**）：

   ```powershell
   Set-ItemProperty -Path "HKLM:\SYSTEM\CurrentControlSet\Services\WebClient\Parameters" -Name "FileSizeLimitInBytes" -Value 0xffffffff -Type DWord
   Restart-Service WebClient
   ```

   > **4GB 单文件硬限制说明**：`FileSizeLimitInBytes` 是 Windows 注册表的 32 位 `DWORD` 值，原生 `WebClient` 单文件传输上限无法突破 4GB。若需在 Windows 上挂载或读写超过 4GB 的单个文件（如大体积镜像、无损视频），请改用 `rclone mount`、WinSCP、Cyberduck 或专用 S3 客户端。

3. **HTTP 匿名与可选自定义域名**：
   - 本地回环不配置 `server.username`/`password`（匿名访问）时，Windows 默认允许直连 `http://127.0.0.1:18080/dav`，无需修改 `BasicAuthLevel`。
   - 若希望资源管理器里显示友好主机名而非 `127.0.0.1`，可在 `C:\Windows\System32\drivers\etc\hosts` 添加 `127.0.0.1 omni-dav`，挂载时传入 `OMNI_DAV_URL=http://omni-dav:18080/dav`。

## 5. 内网 S3 离线防卡死机制（503 Fast-Fail）

在笔记本上同时挂载公网存储与公司/家庭内网 MinIO 时，离开内网后 Windows 资源管理器仍可能向 `Z:\s3-office\` 发送目录列举请求（`PROPFIND`）。

`omni-dav` 为每个 S3 租户内置了**纯被动熔断器**，避免资源管理器假死：

- **快速超时触发熔断**：首次访问离线的内网 S3 时，按 `connectTimeout`（默认 `3s`）快速失败并打开该租户的熔断器。
- **冷却期微秒级 503 Fast-Fail**：在指数退避冷却期内（默认 `30s -> 60s -> 120s -> 5m`），资源管理器对该租户的后续探测直接返回 `HTTP 503 Service Unavailable` 与 `Retry-After` 响应头，不再阻塞等待 TCP 超时，Explorer 不会卡死。
- **租户间完全隔离**：`s3-office` 熔断期间，`Z:\main\`（百度网盘）与 `Z:\s3-public\`（公网 S3）仍正常访问，互不拖累。
- **零后台轮询省电**：熔断器纯被动驱动，无后台心跳探测，笔记本离线或电池供电时不会产生额外唤醒和耗电；连回内网并过冷却窗口后，下一次访问自动半开探测并恢复正常。

## 6. 开机自启动与自动挂载（任务计划程序）

仓库在 `deploy/windows/` 下提供了 PowerShell 5.1+ 兼容脚本（普通用户权限即可运行，隐藏窗口后台执行，无需管理员权限）：

- [omni-dav-mount.ps1](../deploy/windows/omni-dav-mount.ps1)：轮询 `/healthz` 就绪后执行 `net use Z: http://127.0.0.1:18080/dav /persistent:no`，支持环境变量与参数覆盖。
- [install-task.ps1](../deploy/windows/install-task.ps1)：注册 `omni-dav`（登录自启 + 异常退出自动重启）与 `omni-dav-mount`（登录后延迟 5 秒自动映射网络盘符）两个计划任务。
- [uninstall-task.ps1](../deploy/windows/uninstall-task.ps1)：断开映射盘符并清理这两个计划任务。

在仓库根目录执行安装（需已放置 `%USERPROFILE%\.local\bin\omni-dav.exe`）：

```powershell
powershell -ExecutionPolicy Bypass -File .\deploy\windows\install-task.ps1
```

验证与卸载：

```powershell
# 查看网关健康检查
Invoke-RestMethod http://127.0.0.1:18080/healthz

# 查看多租户状态与 S3 熔断器状态
Invoke-RestMethod http://127.0.0.1:18080/status

# 手动挂载（支持覆盖盘符或地址）
powershell -ExecutionPolicy Bypass -File "$env:USERPROFILE\.local\bin\omni-dav-mount.ps1" -Drive Z:

# 卸载挂载与计划任务
powershell -ExecutionPolicy Bypass -File .\deploy\windows\uninstall-task.ps1
```
