# misstube

轻量级、自托管的 MissAV HLS 下载器，带 Web 管理界面。  
**Go 单二进制 + 内嵌前端 + ffmpeg remux**，不依赖数据库或外部前端资源。

> **免责声明**
>
> 本项目仅供个人学习、备份你已获授权访问的内容。MissAV 的版权状态和内容合法性由你所在地区的法律和站点条款决定；yt-dlp 上游已将该站点归类为 `piracy/illegal`。公开部署或传播内容带来的风险由使用者自行承担。
>
> 本项目与 MissAV、MeTube、yt-dlp 均无关联，也不包含任何视频内容。站点页面、CDN 地址或反爬策略随时可能变化，届时解析器可能需要更新。

## 特性

- **单二进制**：Go 1.27，无运行时解释器，Linux/amd64 与 Linux/arm64 均可构建
- **内嵌 WebUI**：无需 Node 运行时，原生 HTML/CSS/JS，响应式布局
- **High-performance HLS 下载**：并发下载分片、自动重试、断点续传、合并为 MP4
- **MissAV 专用解析**：自动切换到 `missav.media` 页面、解析混淆 JS 中的 m3u8、统一到 `c.surrit.com`
- **浏览器 TLS 指纹**：CDN 有 Cloudflare 被动校验，媒体请求使用 Chrome 154 TLS/HTTP2 指纹
- **代理策略**：页面固定走代理；视频流支持 `auto` / `proxy` / `direct`
- **队列和历史**：Web 管理任务、取消/重试、删除记录或文件
- **持久化状态**：重启后自动继续未完成任务，保留已有分片
- **可选登录认证**：通过环境变量开关启用，账号密码在 WebUI 中设置，网页内登录 + 会话 Cookie
- **Docker 友好**：小型多阶段镜像，支持 PUID/PGID、健康检查

## 快速开始

### 使用 GHCR 镜像

镜像发布并设为公开后，可直接从 GHCR 部署，无需本地构建：

```bash
cp .env.example .env
docker compose -f compose.image.yaml pull
docker compose -f compose.image.yaml up -d
```

默认使用 `ghcr.io/jason-shf/misstube:latest`；如需固定到已发布的版本，可在 `.env` 中设置 `MISSTUBE_IMAGE_TAG`。
若已经使用源码构建方式启动服务，请先执行 `docker compose down`，避免容器名或端口冲突。

### 从源码构建

在仓库根目录从源码构建并启动：

```bash
cp .env.example .env
# 按需设置 MISSTUBE_AUTH_ENABLED；代理等参数启动后在 WebUI 设置页配置
docker compose up -d --build
```

打开 `http://<主机IP>:8080`。

如果从源码构建，镜像中已包含 ffmpeg；通常不需要额外安装。

## 使用

1. 粘贴 MissAV 视频链接，例如 `https://missav.ai/en/xxxx-000` 或 `https://missav.media/en/xxxx-000`
2. 点击“解析”，选择画质
3. 点击“开始下载”
4. 在“进行中”查看进度，在“历史”中下载或删除文件

页面托管目录默认为容器内 `/downloads`，对应 compose 的 `./downloads`；状态文件在 `/data`。

## 工作原理

```text
页面请求 (missav.media)   -> 标准 HTTP 客户端（可选代理）
页面混淆 JS                -> 提取视频 UUID / playlist.m3u8
CDN 媒体请求 (c.surrit.com) -> tls-client Chrome 154 profile
HLS 分片                    -> 并发下载到 downloads/.misstube-tmp/<task>
分片合并                    -> ffmpeg -c copy -> MP4
```

MissAV 主域名（`.ai` / `.ws` / `.live`）会触发 Cloudflare 人机验证；页面解析优先使用
`missav.media` 镜像。CDN 侧同样有 Cloudflare 校验，所以媒体请求必须伪装浏览器
TLS 指纹，并且需要干净的出口 IP。

### CDN 代理策略

- `auto`（默认）：先尝试配置的代理；如果代理出口被 Cloudflare 拦截（403），自动换用直连
- `proxy`：视频流只走代理；未配置代理时视频流请求会报错，不会回退到直连
- `direct`：视频流只走直连

页面请求始终使用配置的代理。

> `auto` 在代理被拦截时可能将本机公网 IP 暴露给视频 CDN。对隐私敏感时请使用 `proxy`，
> 并确保代理出口没有被 Cloudflare 标记。若 `auto` 曾回退到直连，之后想重新优先使用代理，
> 可在设置页重新保存一次设置以重建媒体客户端。

## 配置

### 环境变量

所有功能设置（账号密码、代理地址、视频流 CDN 代理策略、分片并发、同时下载任务数）都在 WebUI
设置页完成，**不需要写进 `.env` 或 compose**；设置保存在 `data/settings.json`，认证凭据保存在
`data/auth.json`（密码为 bcrypt 哈希，不保存明文）。

compose / `.env` 只保留两个部署变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `MISSTUBE_AUTH_ENABLED` | `false` | 是否启用网页登录认证；启用后首次访问在页面内初始化账号密码 |
| `MISSTUBE_HOST_PORT` | `8080` | 宿主机映射端口 |

关闭认证时请只在可信网络使用；向其他用户开放之前，请开启认证并通过 HTTPS 访问。

容器默认使用 `PUID=1000`、`PGID=1000`、`TZ=Asia/Shanghai`；如需调整，可自行在 compose 中补充。
本地开发时仍可用 `MISSTUBE_PORT`、`MISSTUBE_DOWNLOAD_DIR`、`MISSTUBE_DATA_DIR`、
`MISSTUBE_FFMPEG` 微调运行参数，正常部署无需设置。

### 设置页

WebUI 右上角“设置”支持：

- 账号与密码（启用登录认证时，使用“保存登录凭据”单独保存）
- 页面代理地址：输入后点击“测试代理”，服务端会通过该代理向 `https://example.com/` 发出请求，最多等待 8 秒。测试不会保存设置，也不代表目标视频站点或 CDN 一定可访问。
- 视频流 CDN 代理策略
- 分片并发
- 同时下载任务数

## HTTP API

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/api/health` | 健康检查，无认证 |
| `GET` | `/api/auth/status` | 认证状态（含是否需要初始化账号），无认证 |
| `POST` | `/api/auth/setup` | 首次设置账号密码并登录（仅在尚未设置凭据时可用） |
| `POST` | `/api/login` | `{"username":"...","password":"..."}`，登录并写入会话 Cookie |
| `POST` | `/api/logout` | 退出登录，清除会话 Cookie |
| `POST` | `/api/auth/credentials` | 修改账号/密码（需登录，密码留空表示不修改） |
| `GET` | `/api/state` | 设置、任务和版本 |
| `POST` | `/api/probe` | `{"url":"..."}`，解析视频与可用画质 |
| `POST` | `/api/tasks` | `{"url":"...","quality":"best"}`，加入队列 |
| `POST` | `/api/tasks/{id}/cancel` | 取消任务 |
| `POST` | `/api/tasks/{id}/retry` | 重试失败/取消的任务，复用已有分片 |
| `DELETE` | `/api/tasks/{id}` | 删除任务记录；`?delete_file=true` 同时删除 MP4 |
| `GET` | `/api/tasks/{id}/file` | 下载已完成的 MP4 |
| `POST` | `/api/settings` | 更新设置 |
| `POST` | `/api/settings/test-proxy` | 测试 `{"proxy":"http://host:port"}` 指定的代理，不保存设置 |

`quality` 可以是 `best`、`worst` 或具体高度（如 `1080`）。

## 开发

要求：

- Go 1.27+
- ffmpeg
- Node（可选，仅用于检查前端 JS 语法）

```bash
go test ./...
go vet ./...
go run .
```

前端位于 `web/`，通过 `//go:embed` 打进二进制；不需要单独的构建步骤。

## 已知限制

- CDN 使用 Cloudflare 被动校验。如果代理出口和直连都被拦截，任务会失败；当前版本不内置
  浏览器交互式挑战求解器，需要更换更干净的出口 IP 或稍后重试。
- 站点改版后，页面 m3u8 提取和 CDN 地址可能失效，需要更新解析器。
- HLS 支持常见 MPEG-TS、AES-128 加密分片；不包含 `EXT-X-MAP`、`EXT-X-BYTERANGE`、
  SAMPLE-AES 和 DRM。
- 媒体主机限定为 `*.surrit.com` 和 `*.mrstcdn.store`；若站点更换 CDN，需要更新白名单。
- 只聚焦单视频下载，不包含订阅、批量频道扫描等功能。
- 本项目不是 MeTube 的替代品（MeTube 支持的站点范围更广）；它是针对 MissAV 的轻量专用实现。

## License

[MIT](LICENSE)
