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
