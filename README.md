# OTApp

OTApp 用于分发 Android、iOS 和 Windows 应用，用户可通过分享链接或二维码下载安装包。

- **Android 分发** · 上传 APK 后，用户可通过分享页直接下载。
- **iOS 分发** · 支持 IPA 自动签名和 OTA 安装。
- **Windows 分发** · 托管 EXE 和 ZIP，支持在同一应用的不同版本间切换格式。
- **项目管理** · 在同一项目中管理三个平台的应用，分享页可切换平台。
- **版本管理** · 发布新版本、编辑更新日志、启停分发，并可切回历史版本。
- **自动更新** · 构建脚本可使用管理员令牌上传并启用已有应用的新版本。

## Docker Compose 部署

将 `docker-compose.yml` 放到 Linux amd64 服务器的部署目录。已有实例请在原目录更新配置，保留原有的 `./data` 数据目录和自定义端口。默认拉取 `ghcr.io/upendlab/otapp:latest`。

若镜像需要鉴权，先执行 `docker login ghcr.io -u 你的GitHub用户名`，在密码提示处输入有权读取该包且具备 `read:packages` 权限的 GitHub 个人访问令牌（classic）。

```sh
docker compose pull otapp
docker compose up -d otapp
docker compose logs --tail=50 otapp
```

首次启动后访问 `http://服务器地址:8188/admin`，使用启动日志中的初始化码设置管理员账号和密码。

正式 Release 发布后会同时生成版本标签和 `latest`。预发布和手动构建不会更新 `latest`。升级时执行 `docker compose pull otapp && docker compose up -d otapp`。

如需回退，请在同目录的 `.env` 中设置 `OTAPP_VERSION=v1.0.0`，再执行升级命令。删除该设置后即可恢复跟随 `latest`。

若最新正式 Release 已有镜像但缺少 `latest`，在 GitHub Actions 的 Publish Docker image 工作流中选择主分支，勾选「仅将 latest 指向最新正式 Release 的已有镜像」后运行。该操作只同步标签。

Windows 的版本字段、自动上传示例和检查更新接口见 [Windows 接入说明](docs/windows.md)。

## 上传、签名与运行统计

- `OTAPP_MAX_PACKAGE_MB` 控制单个安装包大小，默认 2048 MiB。Compose 可在同目录的 `.env` 设置该值。反向代理的请求上限应额外留出 10 MiB 表单空间。
- 同时接收 2 个安装包，每次接收最长 30 分钟。超限返回 413，并发已满返回 429。Windows、Linux、macOS 和 FreeBSD 在写入时检查磁盘余量，低于 128 MiB 时返回 507。启动时清理超过一小时的上传和发布临时文件。
- 同时执行 2 个签名任务，另可排队 8 个，队满后由状态轮询重试。每次 zsign 最长运行 5 分钟，输出最多保留 32 KiB。签名包过期会自动重新签名。
- 管理员可用 `GET /api/admin/apps?page=1&page_size=50` 分页查询。每页最多 200 条，返回 `total`、`page`、`page_size`。不传分页参数时保留全量结果。
- 登录后访问 `GET /api/admin/metrics` 可查看自启动以来各路由请求量、累计和最长耗时（微秒）、SQLite 连接池等待次数和等待时间（纳秒）、签名任务量和累计耗时（毫秒）、当前上传数及数据盘可用字节数。统计随进程重启重置。
