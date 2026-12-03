# 百度网盘驱动对接规范（Baidu Netdisk Provider）

首期实现仅对接 **百度网盘官方开放平台 OpenAPI**（非网页爬虫/非非官方私有接口），以保证接口稳定性、结构化可观测性与较低的封号风控概率。

> 协议细节参考 `OpenListTeam/OpenList` 的 `drivers/baidu_netdisk` 已验证逻辑，但完全独立抽离实现，严禁引入外部网盘聚合库作为 Go 依赖。

## 1. 双模式认证与 Token 自动续期

### 1.1 刷新模式

1. **百度官方 OAuth2 刷新（默认，`tenants.<name>.baidu.useOnlineAPI: false`）**：
   - 凭证策略：若 `clientID` 与 `clientSecret` 均留空，配置加载器自动注入内置的 OpenList 公开桌面端 OAuth 凭证（`DefaultBaiduClientID` / `DefaultBaiduClientSecret`），免去个人申请开发者应用；若用户仅填写了其中一个字段而另一字段留空，校验阶段直接显式报错，绝不静默补全。
   - 请求：`GET https://openapi.baidu.com/oauth/2.0/token?grant_type=refresh_token&refresh_token=...&client_id=...&client_secret=...`。
2. **OpenList 在线 API 刷新（可选，`tenants.<name>.baidu.useOnlineAPI: true`）**：
   - 请求：`GET https://api.oplist.org/baiduyun/renewapi?refresh_ui=<rt>&server_use=true&driver_txt=baiduyun_go`（允许通过 `onlineAPIURL` 覆盖）。
   - 解析返回的 `access_token`、`refresh_token` 及错误字段 `text`；任何非预期响应显式返回错误，不静默忽略。

### 1.2 终端初始化授权（`omni-dav auth --tenant <name>`）

- **`--tenant` / `-t`（必填）**：显式指定目标租户名（须满足 `^[a-zA-Z0-9][a-zA-Z0-9._-]*$` 且不含 `..`）。
- **默认 / `--device`**：通过 `config.LoadOrBootstrap(cfgPath, tenant)` 在默认路径缺失时自动初始化多租户最小配置（`0600`），调用 `https://openapi.baidu.com/oauth/2.0/device/code`（`scope=basic,netdisk`），向终端输出预填授权码的跨机浏览器 URL（`https://openapi.baidu.com/device?code=<user_code>`）与 `user_code` / `qrcode_url`，按 `interval` 轮询 `grant_type=device_token` 换取初始凭证并经 `uinfo` 校验后，以 `"baidu:<tenant>"` 键写入 `TokenStore`。
- **`--refresh-token`**：接收用户输入的 `refresh_token`，立即执行一次刷新并用 `/rest/2.0/xpan/nas?method=uinfo` 验证凭证有效性，验证通过后以 `"baidu:<tenant>"` 键写入 `TokenStore`（不可与 `--device` 同时指定）。

### 1.3 多租户隔离、并发与持久化约束

- **多租户键隔离**：`baidu.NewProvider(tenant, cfg, tokenStore, ...)` 校验租户名并将 `TokenKey(tenant)`（即 `"baidu:<tenant>"`）作为 `Provider.Name()` 与 `TokenStore` 存储键，日志默认附带 `tenant` 字段。运行时严格按 `"baidu:<tenant>"` 查找和落盘，**绝不回退旧 `"baidu"` 键**。
- 百度 OAuth2 刷新会轮换 `refresh_token`，**每次刷新成功必须立即通过 `TokenStore` 原子写回磁盘**（`CreateTemp` + `Chmod(0600)` + `Sync` + `Rename`）。
- 使用 `golang.org/x/sync/singleflight` + `sync.Mutex` 按 `baidu:<tenant>` 键确保同一租户在同一时刻的多个并发请求只会触发一次远端刷新，且在进入 `singleflight` 后重新读取最新 `refresh_token`。
- 提前刷新窗口默认为 **1 小时**（距离 `ExpiresAt <= 1h` 即提前刷新）。

## 2. 核心 API 链路

### 2.1 会员等级探测与限流（Client 初始化）

- 调用 `GET https://pan.baidu.com/rest/2.0/xpan/nas?method=uinfo` 获取账号 `vip_type`：
  - `0`（普通用户）-> **4MB** 分片
  - `1`（普通 VIP）-> **16MB** 分片
  - `2`（SVIP）-> **32MB** 分片
  - 当配置 `baidu.partSizeMB > 0` 时，优先采用配置值。
- 客户端内置基于 `baidu.tpsLimit`（默认 `3`）的轻量速率限制，防止高频 API 触发频控。

### 2.2 目录列举与元信息（List / Stat）

- `List`：调用 `GET https://pan.baidu.com/rest/2.0/xpan/file?method=list`，按 `start` / `limit=1000` 循环分页拉取直到不足一页，确保大目录无遗漏；返回给上层的 `Entry.Path` 统一剥离 `baidu.remoteRoot`。
- `Stat`：根目录 `/` 直接返回目录 `Entry`；子路径通过查询父目录列表精确匹配目标项，不存在时返回 `provider.ErrNotFound`。

### 2.3 流式下载（Open）

1. 先通过 `Stat` 获取目标文件 `fs_id`；
2. 调用 `GET https://pan.baidu.com/rest/2.0/xpan/multimedia?method=filemetas&fsids=[...]&dlink=1` 获取临时下载直链 `dlink`；
3. 请求 `dlink` 时必须携带 `access_token` query 参数与配置中的 `User-Agent`（默认 `pan.baidu.com`），允许跟随 302 重定向，并透传 `Range: bytes=<start>-<end>` 请求头实现按需偏移/断点读取。

### 2.4 流式分片上传（Put）

- **空文件约束**：百度网盘 OpenAPI 不支持 0 字节分片上传，遇到 `size == 0` 时驱动显式返回 `ErrBaiduEmptyFilesNotAllowed`；同步引擎遇到 0 字节本地文件时记录告警日志并跳过。
- **内存与校验计算**：
  - 若输入为 `*os.File` 或支持 `io.ReaderAt + io.Seeker`，按分片流式两遍读取计算全文件 `content-md5`、前 `256KB` `slice-md5` 与各分片 `block_list`；
  - 若输入为未知大小或纯管道流（如 `enc` 实时加密管道），将分片流式落入有界临时文件逐片计算 MD5 并上传后立即删除，严禁整文件读入内存。
- **上传四步链路**：
  1. `precreate`（`POST /rest/2.0/xpan/file?method=precreate`，`rtype=3` 覆盖同名文件）：若返回 `return_type == 2` 表示命中秒传，直接构造返回 `Entry`；
  2. `locateupload`（`GET /rest/2.0/pcs/file?method=locateupload`）：获取最优上传节点域名；若接口异常则显式记录 `slog` 告警并使用备用域名 `https://d.pcs.baidu.com` 或配置的 `baidu.uploadAPI`；
  3. `superfile2`（`POST <upload_host>/rest/2.0/pcs/superfile2?method=upload`）：使用 `io.SectionReader` + `multipart.Writer` 受 `uploadThread` 并发控制上传各分片；若检测到 `uploadid` 无效或过期（如 invalid/expired/not found），显式记录日志并重新 `precreate` 重传，不可静默忽略；
  4. `create`（`POST /rest/2.0/xpan/file?method=create`）：提交 `path`、`size`、`isdir=0`、`uploadid`、`block_list`、`rtype=3` 以及 `local_ctime` / `local_mtime`。

### 2.5 文件管理（Mkdir / Remove / Move / Copy）

- `Mkdir`：支持逐级创建不存在的父目录（`POST /rest/2.0/xpan/file?method=create`，`isdir=1`），目录已存在时保持幂等。
- `Remove` / `Move` / `Copy`：调用 `POST /rest/2.0/xpan/file?method=filemanager&opera={delete|move|rename|copy}`。

## 3. 错误码治理与风控重试

百度 OpenAPI 常在 HTTP `200` 响应体中返回业务错误码 `errno != 0`，驱动统一解析并按规则处置（**严禁静默吞错**）：

- **凭证失效（`111`、`-6`、`20016`、`20017`）**：调用 `TokenStore.Refresh(..., force=true)` 触发 `singleflight` 强制续期后重试一次；若重试仍失败则显式报错。
- **频控与系统繁忙（`31034`、`31066`）**：执行带上限的指数退避重试，并输出结构化重试日志；超过最大重试次数后显式返回错误。
- **其余非 0 `errno` 或 HTTP 异常**：立即记录 `slog.Error` 并返回带 `errno` 与错误消息的结构化错误。
- **敏感参数脱敏**：HTTP 客户端在返回 `*url.Error` 前自动将查询参数中的 `access_token`、`refresh_token`、`client_secret`、`refresh_ui` 替换为 `REDACTED`，避免日志或 `/status` 中的 `lastError` 泄露凭证。
