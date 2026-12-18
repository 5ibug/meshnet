[← 返回 README](../README.md)

# 发布新版本

1. 修改 `VERSION`（语义化版本，如 `0.5.0`）并提交，然后推送同名标签：

   ```bash
   git tag v$(cat VERSION) && git push origin main --tags
   ```

   GitHub Actions 会自动编译全部安装包，并创建带 `SHA256SUMS` 的 Release。也可以在 macOS 上运行 `./build.sh` 本地打包。

2. 在管理后台“版本”页创建同名版本，填写更新说明（每行一条），为各平台上传安装包，然后发布。macOS 要上传两个文件：“macOS 安装镜像”上传 `.dmg`（首页下载用），“macOS 压缩包”上传 `.zip`（客户端自动更新用）。Android、iOS、飞牛 fnOS 的安装包来自各自仓库的 Release。勾选“重要更新”时客户端不能跳过这个版本。

   安装包也可以放在对象存储或其他网站，在后台填写“外部地址”：保存时服务器会把文件下载一遍，记下大小和 SHA-256（填写了 SHA-256 时会核对是否一致）。之后首页和客户端直接从这个地址下载，适合用 CDN 或对象存储加速。

3. 发布后首页立即显示新版本；客户端最多 6 小时检查一次，桌面客户端会弹出更新对话框，`meshnet status` / `meshnet tui` 会提示。开启了自动更新（`meshnet set --auto-update=true` 或桌面客户端底部的“自动更新”）的设备会自动下载安装。

   自动安装要求安装包是 `build.sh` 打出的 `.zip` / `.tar.gz`，并带有 SHA-256（上传的文件和外部地址都会自动计算）。后台服务替换程序后退出，由 systemd / launchd / Windows 服务管理器重新启动；桌面客户端替换自身后重新打开。

公开接口：`GET /api/release/latest?platform=darwin-arm64`（检查更新）、`GET /api/releases`（版本列表）、`GET /download/latest/<平台>`（跳转到最新安装包；平台为 `darwin-dmg`、`darwin`、`windows-amd64-setup`、`windows-arm64-setup`、`windows-amd64`、`windows-arm64`、`linux-amd64`、`linux-arm64`、`android`、`ios`、`fnos-x86`、`fnos-arm`；`darwin-dmg`、`windows-*-setup` 和 `fnos-*` 只用于网页下载，客户端检查更新时拿到的是压缩包）。
