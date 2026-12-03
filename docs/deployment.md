# 部署与运维说明（Deployment）

## 1. JSONC 配置设计

`omni-dav` 采用单文件 **JSONC** 配置（支持 `//` 单行注释、`/* */` 块注释、尾逗号，以及路径前缀 `$HOME` / `${HOME}` 展开）。

- **默认路径**：`~/.config/omni-dav/config.json`（可通过 `--config` 覆盖）
- **完整示例**：参见仓库根目录 [config.example.json](../config.example.json)

关键配置段说明：

| 配置段 | 说明 |
| --- | --- |
| `server` | `listen`（默认 `127.0.0.2:18080`，仅回环）、`davPrefix`（默认 `/dav`）、`hostname`（默认 `os.Hostname()`）、可选 BasicAuth `username`/`password`（不可只配其一） |
| `tokenStorePath` | OAuth2 Token 持久化路径，默认 `$HOME/.local/share/omni-dav/tokens.json`（权限 `0600`） |
| `statePath` | 本地同步状态索引路径，默认 `$HOME/.local/share/omni-dav/state.json` |
| `tenants` | 多租户云盘账号映射（**必填且非空**，旧顶层 `baidu` 字段已移除并被严格拒绝，不做单租户回退）。租户名须满足 `^[a-zA-Z0-9][a-zA-Z0-9._-]*$` 且禁止包含 `..`。每个租户下配置 `baidu` 段：`remoteRoot`（默认 `/dav`）、`useOnlineAPI`（默认 `false`）、`onlineAPIURL`、`clientID`/`clientSecret`（`useOnlineAPI=false` 且二者皆空时自动填充内置公开桌面端应用凭证；仅填其一会报错）、`partSizeMB`（`0` 按 VIP 自动）、`uploadThread`（默认 `3`）、`tpsLimit`（默认 `3`）、`downloadUA`（默认 `pan.baidu.com`） |
| `encryption` | `key`（顶层共享，base64 编码的 32 字节 AES-256 密钥；留空且启用了加密插件时，`serve`/`push` 会自动生成新钥写回配置并打 WARN 日志提示备份；也可 `omni-dav keygen [--force]` 手动生成，已有非空密钥必须 `--force` 才能替换） |
| `dirs` | 待同步本地目录列表，支持 `tenant`（**必填**，必须引用 `tenants` 中已定义的租户名，无默认租户回退）、`localPath`（**必填且全局唯一**）、`remotePath`（可选，默认 `/{hostname}/{real-dir}`；`(tenant, name)` 与 `(tenant, remotePath)` 在租户内唯一）、`plugins`（`enc` / `archive+enc`，旧名 `gpg` / `archive+gpg` 已移除并显式报错提示改名）、`excludes`、`skipHidden`、`watch`、`interval`、`debounce` |

> 安全约束：若配置解析失败、文件缺失、包含未知字段（如旧顶层 `baidu`）或必填字段校验不通过，程序将直接返回错误并退出，**不会静默回退默认值**。仅当未显式指定 `--config` 且默认路径 `~/.config/omni-dav/config.json` 尚不存在时，`omni-dav auth --tenant <name>` 会自动生成权限 `0600` 的多租户最小合法 JSONC 配置；若显式传入 `--config` 且目标文件不存在，仍严格报错。

## 2. 初始化授权（`omni-dav auth`）

`omni-dav auth` 必须通过 `--tenant`（简写 `-t`）显式指定目标租户，授权凭证在 `tokens.json` 中按 `"baidu:<tenant>"` 键独立隔离存储（如 `"baidu:main"`）。

### 方式 A：Headless Device Code 授权（推荐，默认 `useOnlineAPI: false`）

无需手动申请百度开发者应用或预先创建配置文件，在服务器（如 `my-host`）上直接运行：

```bash
omni-dav auth --tenant main
```

若 `~/.config/omni-dav/config.json` 尚不存在，程序会自动创建 `0700` 目录与 `0600` 最小多租户配置（写入 `tenants.main` 并注入内置公开桌面端 OAuth 凭证），随后向终端输出预填授权码的链接（例如 `https://openapi.baidu.com/device?code=<user_code>`）供跨机在本地浏览器（如 macOS）打开确认，轮询换取 Token 后经 `uinfo` 校验并以键 `"baidu:main"` 写入 `tokens.json`。

### 方式 B：直接注入 `refresh_token`（可配合 `useOnlineAPI: true`）

如已有 `refresh_token` 或希望改用 OpenList 在线刷新接口（将配置中 `tenants.<name>.baidu.useOnlineAPI` 设为 `true`）：

```bash
omni-dav auth --tenant main --refresh-token "<your_refresh_token>"
```

程序会立即调用刷新接口换取新凭证，再调用百度 `uinfo` 验证可用性后以 `"baidu:<tenant>"` 写入 `tokens.json`。

## 3. CLI 子命令与 HTTP 端点说明

```bash
omni-dav auth --tenant <name> [--device | --refresh-token <rt>] [--config <path>]  # -t/--tenant 必填，默认走 Device Code
omni-dav serve [--config <path>]                                                   # 初始化所有租户并启动多租户 WebDAV + 后台同步
omni-dav push [dir | <tenant>/<dir>] [--tenant <name>] [--dry-run]                 # 手动执行增量推送
omni-dav ls [dir | <tenant>/<dir>] [--tenant <name>]                               # 无参数打印配置摘要；带参数对比列举两端文件
omni-dav check [dir | <tenant>/<dir>] [--tenant <name>]                            # 对比本地与远端/state.json 差异
omni-dav status [dir | <tenant>/<dir>] [--tenant <name>] [-w|--watch] [--json]     # 查询运行中 serve 的实时同步进度（2s 轮询或 JSON）
omni-dav keygen [--force]                                                          # 生成 32 字节 AES-256 密钥写回配置并打印指纹
omni-dav encrypt <file|dir> [-o out] [--key <base64> | --key-file <path>] [-f]     # 本地加密文件或目录
omni-dav decrypt <file|dir> [-o out] [--key <base64> | --key-file <path>] [-f]     # 本地解密文件或目录
```

- **目录与租户选择器**：`push`、`ls`、`check`、`status` 均支持 `--tenant`/`-t <name>` 限定租户，或直接传入 `<tenant>/<dir>` 精确定位；传入裸 `<dir>` 时，若全配置内唯一则直接命中，若多个租户存在同名目录则显式报错要求消除歧义。`ls` / `check` / `status` 输出均包含租户列/前缀。
- **HTTP 健康检查与状态端点**：
  - `GET /healthz`：返回 HTTP `200` JSON，格式为 `{"status":"ok","hostname":"<host>","tenants":["main",...]}`。
  - `GET /status`：返回实时同步快照 JSON，顶层包含 `tenants` 列表，每个目录状态对象（`dirs[i]`）包含 `tenant` 字段。`omni-dav status` 读取配置文件中的 `server.listen`（通配地址 `:18080` / `0.0.0.0:18080` / `[::]:18080` 自动规范化为 `http://127.0.0.1:18080/status`，显式业务 IP 原样保留），若配置了 BasicAuth 则自动附带认证头。
- **本地加解密**：`encrypt` / `decrypt` 用于本地手动加解密与自测：输入为文件时输出保持原名加/去 `.enc` 后缀；输入为目录时递归处理，默认输出根分别为 `./encrypted` 与 `./decrypted`（保持相对路径结构与原文件名，可用 `-o` 覆盖）；`.tar.gz.enc` 会自动解密并展开为同名目录。取钥优先级为 `--key` > `--key-file` > 配置文件中的 `encryption.key`，三者皆缺失时显式报错。

## 4. Linux 主机与容器化部署

Linux 宿主机可通过 systemd + `rclone mount` 方式部署（将 `omni-dav serve` 作为后端服务监听 `127.0.0.2:18080`，再通过 `rclone mount` 挂载 `/dav` 至本地目录）；请务必将包含 `encryption.key` 的 `config.json` 与 `tokens.json`、`state.json` 妥善备份并设置 `0600` 权限。

### 单租户存量节点升级迁移

旧版单租户节点升级至多租户版本时，需在重启服务前完成显式迁移（运行时不做旧格式静默回退）：

1. **配置迁移**：将原顶层 `"baidu": {...}` 移入 `"tenants": { "main": { "baidu": {...} } }`，并为每个 `dirs` 条目补充 `"tenant": "main"`；其余字段（`server`、`tokenStorePath`、`statePath`、`encryption`）保持不变。
2. **`tokens.json` 迁移**：将 `tokens.json` 中的顶层键 `"baidu"` 重命名为 `"baidu:main"`，并将对象内的 `"provider"` 字段同步修改为 `"baidu:main"`（保持 `0600` 权限）。
3. **`state.json` 零重传保障**：`state.json` 保持 v1 结构与 `filepath.Clean(localPath)` 键格式不变，无需修改或迁移该文件；只要各目录的 `localPath`、解析后的 `remotePath` 与顶层 `encryption.key` 保持一致，重启后存量同步记录全部直接命中，**不会触发重复上传**。

> 容器场景直接使用仓库根目录 `Dockerfile`（见下节）。

### Linux `inotify` 实例数限制（`EMFILE` 排查）

部分 Linux 桌面发行版（如 Fedora KDE）默认 `fs.inotify.max_user_instances=128`，容易被桌面进程占满。此时若开启 `"watch": true`（或运行 `TestSyncerWatchDebounceAndNewSubdir`），`fsnotify` 初始化会显式返回 `EMFILE (too many open files)` 错误（不会静默降级）。可通过以下任一方式处理：

1. **调大系统限制**（推荐）：在 `/etc/sysctl.d/99-omni-dav-inotify.conf` 中写入 `fs.inotify.max_user_instances=1024` 与 `fs.inotify.max_user_watches=524288` 并执行 `sysctl -p /etc/sysctl.d/99-omni-dav-inotify.conf`；
2. **关闭实时监听**：在对应 `dirs` 条目中配置 `"watch": false`，改为完全依赖 `interval` 周期全量巡检增量推送。

## 5. Docker 构建与运行

仓库根目录 `Dockerfile` 采用多阶段静态编译（`CGO_ENABLED=0`），最终运行镜像基于 `alpine`（含 `ca-certificates` 与 `tzdata`），总体积控制在 25MB 以内。

持久化与健康检查要点：

1. 将宿主机目录挂载到容器内配置路径与 `$HOME/.local/share/omni-dav`（持久化 `tokens.json` 与 `state.json`），避免容器重建后 `refresh_token` 轮换丢失。
2. 加密能力为纯 Go 内置实现（`internal/cryptox`），容器内无需安装任何外部加密依赖，密钥通过配置中的 `encryption.key` 提供。
3. 容器健康检查访问 `GET /healthz`，返回 HTTP `200` JSON。

## 6. 本地 `rclone` WebDAV 联调验证

启动 `omni-dav serve` 后，无需修改全局 `rclone.conf`，可直接使用连接串参数验证 WebDAV 挂载与读写（`url` 与 `vendor` 需用单引号包裹，防止 `rclone` 将 `http:` 中的冒号误判为 remote 分隔符；若配置了 BasicAuth，密码需先经 `rclone obscure` 混淆）：

```bash
# 列出只读虚拟根目录（返回已配置的租户列表，如 main）
rclone lsd ":webdav,url='http://127.0.0.2:18080/dav',vendor='other':" --config /dev/null

# 列出指定租户下的宿主机与同步目录
rclone lsd ":webdav,url='http://127.0.0.2:18080/dav/main',vendor='other':" --config /dev/null

# 单向 copy 验证租户目录上传与读取（不读取 rclone.conf）
rclone copy /tmp/test-src ":webdav,url='http://127.0.0.2:18080/dav/main/my-host',vendor='other':" \
  --config /dev/null --tpslimit 3 --transfers 2 -v
```

> 使用 `rclone mount` 挂载 `/dav` 至 `/mnt/omni-dav` 时，客户端无需改动挂载 URL，即可通过 `/mnt/omni-dav/<tenant>/...` 访问对应租户目录；`/dav/` 根目录为只读，跨租户 `COPY`/`MOVE` 会被服务端以 `403` 拒绝。
