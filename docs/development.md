[← 返回 README](../README.md)

# 从源码编译

需要 Go 1.26 以上。命令行程序不需要 cgo，在任意系统上都能交叉编译：

```bash
go build -o dist/ ./cmd/meshnet ./cmd/meshcontrol ./cmd/meshprobe
GOOS=windows GOARCH=amd64 go build -o dist/ ./cmd/meshnet
```

桌面客户端 `cmd/meshnet-gui` 基于 [Wails v3](https://v3.wails.io/)：Windows 版不需要 cgo，可在任意系统上交叉编译；macOS 版需要在 macOS 上编译（Xcode 命令行工具）；Linux 桌面版暂不提供，Linux 用 `meshnet tui`。

```bash
./build.sh                          # 全部安装包（在 macOS 上）
./build.sh server linux windows     # 只编译这几部分（Linux 上也能用）
```

不经 `build.sh` 直接 `go build` 的版本号是 `dev`，不会检查更新。

测试（端到端测试用用户态网络栈模拟设备，不需要 root）：

```bash
go test -race ./...
```

## 项目结构

| 路径 | 说明 |
|---|---|
| `cmd/meshcontrol` | 服务端 |
| `cmd/meshnet` | 客户端命令行、终端界面、后台服务 |
| `cmd/meshnet-gui` | 桌面客户端（托盘 + 窗口），通过本地接口控制后台服务；`web/` 是窗口页面 |
| `cmd/meshprobe` | 部署自检：本机模拟两台设备登录服务器、经中继互传数据，报告延迟与吞吐 |
| `internal/control` | 控制面：账号、设备、地址分配、网络信息长轮询、版本发布；`web/` 是首页、用户面板、管理后台 |
| `cmd/meshrelay` | 独立中继节点 |
| `internal/relay` | 中继服务端与客户端（HTTP 升级后的帧协议，只转发同账号设备的数据）、票据、多中继选择 |
| `internal/relaynode` | 独立中继节点：加入、心跳、票据认证 |
| `internal/client` | 客户端引擎：登录、虚拟网卡、WireGuard、MagicDNS、本地控制接口、后台服务 |
| `internal/magicsock` | WireGuard 的网络层：一个 UDP 端口复用 WireGuard / STUN / 打洞消息，选择直连或中继 |
| `internal/portmap` | 路由器端口映射（PCP / NAT-PMP / UPnP） |
| `internal/disco` | 打洞消息 Ping / Pong / CallMeMaybe（加密，防伪造） |
| `internal/stun` | STUN 客户端 |
| `internal/tui` | 终端界面 |
| `internal/update` | 版本比较与更新检查 |
| `tools/mkdmg` | 打包用：生成 macOS 拖拽安装镜像（背景图、图标位置、Finder 窗口设置） |
| `internal/e2e` | 端到端测试 |
| `mobile` | 手机客户端的 Go 核心门面（gomobile bind），iOS 和 Android 共用；平台差异用 build tag 区分 |

相关仓库：[meshnet-ios](https://github.com/5ibug/meshnet-ios)（iOS，SwiftUI + Packet Tunnel 扩展）、[meshnet-android](https://github.com/5ibug/meshnet-android)（Android）、[meshnet-fnos](https://github.com/5ibug/meshnet-fnos)（飞牛 fnOS 应用）。手机仓库用 `gomobile bind` 编译本仓库的 `mobile/` 得到网络核心，按发布的 tag 引用；CI 会对 iOS 和 Android 各编译一次，改动 `mobile/` 的导出接口时要同步修改两个手机仓库的调用代码。
