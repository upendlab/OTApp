# Windows 接入说明

## 首次发布

在后台点击「上传应用」，选择 Windows EXE 或 ZIP，填写版本号。应用名称留空时使用去掉扩展名的文件名，也可以上传 PNG 图标。服务端检查 EXE 的 PE 文件头或读取 ZIP 目录，原样保存安装包。ZIP 可包含多个文件，无需约定入口文件名。

每个项目可关联一个 Windows 应用。每个版本托管一个文件，可在不同版本之间切换 EXE 和 ZIP。客户端可通过 `package_type` 区分格式。

## 自动上传新版本

构建脚本向 `POST /api/admin/packages/update` 发送 `multipart/form-data`，使用 `Authorization: Bearer <管理员令牌>`。沿用现有管理员登录接口返回的 `data.token`，令牌只保存在构建环境中。

| 字段 | 说明 |
| --- | --- |
| `app_id` | 必填。后台 Windows 应用列表中的应用 ID，修改分享链接后仍保持不变 |
| `project_id` | 已关联项目时必填，使用项目详情中的数字 ID。独立应用省略该字段 |
| `package` | 必填。上传一个 `.exe` 或 `.zip` 文件，平台由服务端识别 |
| `version` | Windows 必填，例如 `1.2.0`，不超过 64 字节 |
| `build` | 可选字符串，例如 `120`，不超过 64 字节。省略时该版本的构建号为空 |
| `release_notes` | 可选。省略时沿用原更新日志，传入空字符串可清空 |
| `name`、`icon` | 可选。独立应用可以改名，图标支持 PNG。省略时保留现有名称和图标 |

以下 PowerShell 示例将已经关联项目的应用更新为 ZIP。将示例域名和 ID 替换为实际值，并在构建环境中设置 `OTAPP_TOKEN`。

```powershell
curl.exe --fail-with-body "https://ota.example.com/api/admin/packages/update" `
  -H "Authorization: Bearer $env:OTAPP_TOKEN" `
  -F "app_id=a1b2c3" -F "project_id=7" `
  -F "package=@Desktop.zip" -F "version=1.2.0" -F "build=120" `
  --form-string "release_notes=修复启动问题"
```

发布 EXE 时把 `Desktop.zip` 换成 `Desktop.exe`。成功时 HTTP 状态为 200，`data.app` 包含更新后的应用信息。新版本立即成为当前分发版本，已下架的应用仍保持下架状态。

## 客户端检查更新

| 适用场景 | GET 路径 |
| --- | --- |
| 独立应用 | `/api/apps/{应用分享链接名}/releases?platform=windows` |
| 已关联项目 | `/api/apps/{项目链接名}/releases?platform=windows` 或 `/api/projects/{项目链接名}/windows/releases` |

例如，分享页为 `/s/windows/desktop` 时，客户端可以使用如下请求。

```powershell
$response = Invoke-RestMethod 'https://ota.example.com/api/apps/desktop/releases?platform=windows'
$response.data.latest
```

- 读取 `data.latest` 获取当前分发版本，比较 `version` 和可选的 `build`。管理员可回退版本，`data.versions` 的第一条可能与当前分发版本不同。
- `package_type` 为 `exe` 或 `zip`。`file_name`、`file_size`（字节）、`sha256` 和可选的 `release_notes` 来自当前版本。通过 HTTPS 获取元数据并校验下载内容后，再由客户端处理安装或解压。
- `download_url` 是绑定当前版本的签名地址，有效期 30 分钟。过期后重新查询。下架后查询接口返回 HTTP 404。
