# omni-dav

轻量、单二进制、低内存占用的多后端云存储 **WebDAV 网关与多目录增量同步服务**。

## 背景与定位

用于替代重型聚合网盘工具（如 AList）及分散的外部定时备份脚本，将 **云盘驱动桥接**、**标准 WebDAV 挂载**、**本地多目录实时/巡检增量推送** 与 **端到端对称加密** 收敛为一个极简 Go 单二进制服务。

### 核心能力

- **多租户统一存储抽象（`StorageProvider`）**：解耦协议层与云盘驱动，通过 `tenants.<name>` 支持多账号并行挂载与隔离同步（无单租户隐式回退）；首期完整对接 **百度网盘开放平台 OpenAPI**，后续可平滑扩展夸克网盘、123 云盘、天翼云盘、S3 等后端。
- **按租户隔离的鉴权与并发安全续期**：通过 `omni-dav auth --tenant <name>` 完成租户授权（默认基于内置公开桌面端 OAuth 应用走 Headless Device Code 授权，新节点可自动初始化多租户最小配置并打印浏览器一键授权链接；亦支持 `--refresh-token` 注入或切换 OpenList 在线刷新）。`TokenStore` 按 `baidu:<tenant>` 键严格隔离凭证，配合 `sync.Mutex` + `singleflight` 并发防护与 `.tmp` 原子落盘（`0600` 权限），防止 `refresh_token` 轮换失效。
- **多租户标准 WebDAV 网关**：暴露 `/dav` 挂载入口（`/dav/` 只读列举已配置租户，`/dav/<tenant>/...` 路由至对应租户，跨租户 `COPY`/`MOVE` 显式返回 `403`）、`/healthz`（返回 `tenants` 列表）与 `/status`（返回 `tenants` 及每目录所属 `tenant`），支持可选 BasicAuth、按租户隔离的 TTL 目录短缓存及写操作主动失效，兼容 `rclone mount`（挂载至 `/mnt/omni-dav/<tenant>/...`）、macOS Finder 等客户端。
- **多目录自动增量同步**：每个 `dirs` 条目显式声明所属 `tenant`，支持 `fsnotify` 递归监听 + 防抖队列 + 周期性巡检兜底，配合本地 `state.json` 实现 `copy-only` 增量推送（绝不删除远端文件），自动跳过软链接、隐藏文件及 0 字节文件。
- **流式转换插件**：内置 `enc`（逐文件流式加密追加 `.enc`）与 `archive+enc`（目录打包 `tar.gz` 后整体加密上传 `.tar.gz.enc`）插件；加密内核为纯 Go 实现的分块 AES-256-GCM（`internal/cryptox`），不依赖外部 `gpg` 二进制，全程 O(1) 常驻内存。

## 快速开始

1. 初始化租户的百度网盘授权凭证（新节点无需手动建配置，直接运行 `omni-dav auth --tenant <name>` 会自动生成包含该租户的最小 `~/.config/omni-dav/config.json`，并将凭证以 `baidu:<tenant>` 写入 `tokens.json`）：

```bash
# 方式一（推荐）：Headless Device Code 授权，复制输出的预填链接到浏览器授权即可
omni-dav auth --tenant main

# 方式二：使用已有 refresh_token 直接验活写入（可配合 useOnlineAPI=true）
omni-dav auth --tenant main --refresh-token "<your_refresh_token>"
```

2. 按需拷贝或编辑配置文件（JSONC 格式，支持 `//`、`/* */` 注释、尾逗号与 `$HOME` 展开）以添加待同步目录：

```bash
mkdir -p ~/.config/omni-dav
cp config.example.json ~/.config/omni-dav/config.json
chmod 600 ~/.config/omni-dav/config.json
```

3. 启动 WebDAV 服务与后台同步（或单次手动推送）：

```bash
# 查看配置目录映射与插件摘要（支持按租户筛选或 <tenant>/<dir> 选择器）
omni-dav ls
omni-dav ls --tenant main

# 手动增量推送（支持 --tenant、--dry-run 及 <tenant>/<dir>）
omni-dav push --dry-run
omni-dav push main/notes

# 启动常驻多租户 WebDAV 服务与多目录后台同步
omni-dav serve
```

4. 按需启用加密（配合 `dirs` 条目的 `enc` / `archive+enc` 插件）：

```bash
# 手动生成 32 字节 AES-256 密钥写回配置并打印指纹；
# encryption.key 留空时 serve/push 也会自动生成并写回，同时打 WARN 日志提示备份
omni-dav keygen [--force]

# 本地手动加解密（取钥优先级 --key > --key-file > 配置文件）
omni-dav encrypt <file|dir> [-o out] [-f]   # 目录输出根 ./encrypted，文件保持原名加 .enc
omni-dav decrypt <file|dir> [-o out] [-f]   # 目录输出根 ./decrypted 保持原文件名；.tar.gz.enc 自动展开为目录
```

## 非目标（Non-Goals）

- 不内置 Web 管理后台 / 多用户权限系统
- 不做网盘双向删除同步（`sync` 删远端语义，仅提供 `copy` 增量保护备份）
- 不做在线媒体转码、刮削或离线下载代理

## 文档导航

- [AGENTS.md](./AGENTS.md) — 面向实现 Agent 的工程规范与约束
- [config.example.json](./config.example.json) — 完整 JSONC 配置示例与字段说明
- [docs/architecture.md](./docs/architecture.md) — 分层架构、接口抽象与目录同步设计
- [docs/providers/baidu-netdisk.md](./docs/providers/baidu-netdisk.md) — 百度网盘驱动对接规范、VIP 分片与防风控细节
- [docs/deployment.md](./docs/deployment.md) — 配置、CLI、homelab 与 Docker 部署指南
