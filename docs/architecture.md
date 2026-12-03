# 架构设计（Architecture）

## 1. 设计目标

将多个云盘/对象存储的私有 API 统一抽象为标准 **WebDAV** 网关与多目录增量备份引擎，重点保证：

1. **极简与低开销**：单进程服务、无前端冗余，采用流式传输与有界分片缓冲，常驻内存可控（`MemoryMax=128M`）。
2. **可扩展性**：通过 `StorageProvider` 与 `TransformPlugin` 接口分别解耦云盘驱动与内容转换（如对称加密）。
3. **数据安全与并发可靠**：`TokenStore` 使用 `singleflight` 保护 `refresh_token` 轮换；同步引擎严格采用 `copy-only` 增量语义，永不删除远端文件；关键异常显式报错并记录结构化日志（`slog`），禁止静默降级。

## 2. 分层架构

```text
WebDAV Client (rclone mount / Finder)          Local Directories (config.dirs, 显式绑定 tenant)
        │                                              │
        ▼                                              ▼
HTTP Server (/healthz, /status, {davPrefix})   Sync Engine (internal/syncer)
  + Constant-Time BasicAuth                      ├── fsnotify 递归监听 + Debounce 防抖
        │                                        ├── 定期全量巡检 (Interval)
        ▼                                        ├── 内置排除 (.git, .DS_Store, 软链, 隐藏文件, 0字节)
Multi-Tenant WebDAV (internal/dav)               ├── state.json 增量状态索引 (key: localPath)
  ├── MultiFS: /dav/ 只读列举租户                └── TransformPlugin (enc / archive+enc)
  ├── TenantFS: /dav/<tenant>/{host}/{dir}/...         │
  ├── 跨租户 COPY/MOVE 显式返回 403                    │
  └── 按租户隔离 TTL 目录短缓存 (写操作主动失效)       │
        │                                              │
        └──────────────────────┬───────────────────────┘
                               ▼
              StorageProvider per Tenant (internal/provider)
                               │
              ┌────────────────┴────────────────┐
              ▼                                 ▼
  provider/baidu (baidu:<tenant>)       后续扩展 (夸克 / 123 / S3 等)
              │
              ▼
  TokenStore (internal/store: 按 "baidu:<tenant>" 隔离, singleflight + 0600 原子落盘)
```

## 3. 项目目录结构

```text
omni-dav/
├── cmd/
│   └── omni-dav/
│       └── main.go              # CLI 入口（auth / serve / push / ls / check / status / keygen / encrypt / decrypt）
├── internal/
│   ├── config/                  # JSONC 配置解析（注释、尾逗号、$HOME 展开、严格校验）
│   ├── cryptox/                 # 分块 AES-256-GCM 流式加密内核（64KiB 分帧 + STREAM nonce 派生）
│   ├── store/                   # TokenStore（singleflight 串行刷新 + .tmp 原子落盘）
│   ├── provider/
│   │   ├── provider.go          # StorageProvider 接口、Entry 与统一哨兵错误定义
│   │   └── baidu/               # 百度网盘 OpenAPI 驱动
│   │       ├── types.go         # 协议数据结构与错误码定义
│   │       ├── auth.go          # OpenList 在线刷新、OAuth2 刷新与 Device Code 授权
│   │       ├── client.go        # 速率限制（TPSLimit）、Token 失效重试与频控退避
│   │       ├── upload.go        # VIP 分片协商、precreate/locateupload/superfile2/create
│   │       └── provider.go      # StorageProvider 接口实现
│   ├── plugin/                  # 内容转换插件（enc 逐文件加密 / archive+enc 归档加密）
│   ├── dav/                     # 多租户 WebDAV 适配（MultiFS / TenantFS 与按租户 TTL 目录缓存）
│   ├── syncer/                  # 多租户多目录增量同步引擎、fsnotify 监听与 state.json 持久化
│   └── server/                  # HTTP 服务（/healthz、/status 与 BasicAuth 多租户 WebDAV 挂载）
├── docs/
├── Dockerfile
├── config.example.json
└── go.mod
```

## 4. 核心接口抽象

### 4.1 `StorageProvider`（`internal/provider/provider.go`）

统一错误哨兵：`ErrNotFound`、`ErrNotSupported`、`ErrAlreadyExists`。

通用元信息结构 `Entry`（`Path` 均为剥离 `RemoteRoot` 后以 `/` 开头的标准化 POSIX 路径）：
`Name`、`Path`、`Size`、`IsDir`、`ModTime`、`CreateTime`、`ETag`。

核心方法集合：

- `Name() string`：返回驱动实例标识（如 `"baidu:<tenant>"`，同时作为 `TokenStore` 隔离键）
- `Stat(ctx, path) (*Entry, error)`：获取文件或目录元信息，不存在返回 `ErrNotFound`
- `List(ctx, dirPath) ([]Entry, error)`：列举直接子项（驱动内部分页拉取全量结果）
- `Open(ctx, path, offset, length) (io.ReadCloser, *Entry, error)`：流式 Range 读取（`length <= 0` 表示读至 EOF）
- `Put(ctx, path, r, size, mtime) (*Entry, error)`：流式/分片上传并覆盖同名文件（返回新建/秒传后的 `Entry`）
- `Mkdir(ctx, path) error`：创建目录（需逐级创建缺失父目录并保持幂等）
- `Remove(ctx, path) error`：删除文件或目录
- `Move(ctx, src, dst) error`：移动或重命名
- `Copy(ctx, src, dst) error`：同后端服务端复制（不支持时显式返回 `ErrNotSupported`）

### 4.2 `TokenStore`（`internal/store/token_store.go`）

- 维护 `Key -> Token{Provider, AccessToken, RefreshToken, ExpiresAt, UpdatedAt}` 映射，文件权限强制 `0600`；多租户场景下百度驱动统一使用 `"baidu:<tenant>"` 作为键（如 `"baidu:main"`），严格匹配不回退旧 `"baidu"` 键。
- `Refresh(ctx, key, force, fn)` 在距离过期 `<= 1h` 或 `force=true` 时，通过 `golang.org/x/sync/singleflight` 按键合并并发刷新请求，且在回调内重新读取最新 `RefreshToken`，写盘采用 `CreateTemp + Chmod(0600) + Sync + Rename` 原子替换；写盘失败时回滚内存状态并返回显式错误。

## 5. 关键工程细节

1. **纯多租户配置与目录路径映射规则**：
   - 配置通过顶层 `tenants` 映射声明所有云盘账号（不再保留顶层 `baidu`，`DisallowUnknownFields` 严格拒绝旧单租户配置）；租户名须满足 `^[a-zA-Z0-9][a-zA-Z0-9._-]*$` 且禁止包含 `..`；
   - 每个 `dirs` 条目必须显式指定 `tenant`（即使仅配置 1 个租户也无默认回退），且 `localPath` 需在全局唯一以保证 `state.json`（v1 格式，键为 `filepath.Clean(localPath)`）无键冲突；`(tenant, effectiveName)` 与 `(tenant, resolvedRemotePath)` 需在租户内唯一；
   - `dirs` 中若显式指定 `remotePath`（必须以 `/` 开头），直接使用该路径；留空时默认映射为 `/{hostname}/{real-dir}`（例如主机 `lewis` 上的 `/home/linran/notes` 映射为该租户 Provider 根目录下的 `/lewis/home/linran/notes`），避免不同宿主机的同名目录在网盘中碰撞。
2. **多租户 WebDAV 路由与缓存失效**：
   - `internal/dav` 通过 `MultiFS` 承载多租户挂载：`/dav/` 为只读虚拟根目录，按字典序返回已配置租户列表；`/dav/<tenant>/...` 委托给对应租户的 `TenantFS`（支持 `/dav/<tenant>/{hostname}/{dir-name}/...` 虚拟挂载及该租户 `remoteRoot` 透传）；
   - `NewMultiHandler` 拦截 `COPY`/`MOVE`，仅允许同租户内服务端复制/移动，跨租户请求显式返回 `403 Forbidden`；
   - 每个租户维护独立的 TTL 目录短缓存，降低 `rclone` 或 Finder 频繁 `PROPFIND` 触发风控的概率；任何写操作（`Put` / `Mkdir` / `Remove` / `Move` / `Copy`）及同步引擎写入后，通过 `InvalidateCache(tenant, remotePath)` 仅失效该租户对应路径及父目录缓存。
3. **分块流式加密管道（`internal/cryptox`）**：
   - 加密内核为纯 Go 实现的分块 AES-256-GCM（STREAM 构造），不依赖外部 `gpg` 二进制：64KiB 明文为一帧，nonce 由「帧标志 + 帧序号」派生（同一把密钥下全局唯一），末帧带结束标志防截断；整个文件只需常驻一个块缓冲区，O(1) 内存流式处理；
   - 密文布局：`16 字节头 = magic "ODAVENC1"(8B) + 密钥指纹(SHA-256 前 8 字节)`，其后为若干帧（`4 字节明文长度 + AEAD 密文 + 16 字节 GCM tag`）；头部同时作为所有帧的 AAD，防止密文头被替换或帧被跨文件拼接；
   - `EncPlugin`（`"enc"`）对单个文件流式加密为临时密文文件并追加 `.enc` 后缀上传；`ArchiveEncPlugin`（`"archive+enc"`）通过 `tar -cz | cryptox` 对目录归档后整体加密上传（`.tar.gz.enc`），全程保持有界磁盘/分片内存占用；
   - AEAD 认证加密保证密钥不符、密文被篡改或截断均显式报错；旧插件名 `gpg` / `archive+gpg` 已移除，配置校验阶段显式报错提示改名，不做兼容。
4. **并发与速率限制**：
   - 百度驱动依据 `tpsLimit` 控制请求速率，按 `uploadThread` 控制并发上传分片数，严禁将大文件整体 `io.ReadAll` 读入内存。
