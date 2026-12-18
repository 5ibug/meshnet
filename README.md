<div align="center">

<img src="docs/images/logo.svg" width="88" alt="MeshNet">

# MeshNet

**把分散在各处的电脑、手机和 NAS 连成一个私有局域网**

能直连就直连，连不上自动中继；基于 WireGuard 全程加密，服务端可以自己部署。

[![Release](https://img.shields.io/github/v/release/5ibug/meshnet?label=%E7%89%88%E6%9C%AC&color=2859ed)](https://github.com/5ibug/meshnet/releases/latest) [![CI](https://github.com/5ibug/meshnet/actions/workflows/ci.yml/badge.svg)](https://github.com/5ibug/meshnet/actions/workflows/ci.yml) [![Go](https://img.shields.io/github/go-mod/go-version/5ibug/meshnet)](go.mod) [![License](https://img.shields.io/github/license/5ibug/meshnet?label=%E8%AE%B8%E5%8F%AF%E8%AF%81)](LICENSE) [![Platforms](https://img.shields.io/badge/%E5%B9%B3%E5%8F%B0-macOS%20%7C%20Windows%20%7C%20Linux%20%7C%20iOS%20%7C%20Android%20%7C%20fnOS-555)](#下载)

[官网](https://mesh.5ibug.net) · [下载](#下载) · [快速开始](#快速开始) · [自建服务端](docs/self-hosting.md) · [问题反馈](https://github.com/5ibug/meshnet/issues)

<img src="docs/images/web-devices.png" alt="网页面板：设备列表与网络拓扑" width="900">

</div>

## 简介

同一个账号下的设备会自动组网，每台设备有固定的虚拟 IP（默认 `10.88.x.x`，每个账号可以自定义网段）和名字（`设备名.mesh`）。远程桌面、SSH、文件共享等任何程序都能直接用，不需要公网 IP，也不需要在路由器上做端口转发。

```
 office-pc (10.88.0.2)                                  macmini (10.88.0.1)
 ┌──────────────┐ ◀──────── WireGuard 直连（P2P）────────▶ ┌──────────────┐
 │ meshnet      │                                          │ meshnet      │
 └──────┬───────┘                                          └──────┬───────┘
        │        ┌────────────────────────────────────┐           │
        └──────▶ │ meshcontrol：账号、设备、分配地址、   │ ◀─────────┘
                 │ 下发网络信息、打洞协调、中继兜底       │
                 └────────────────────────────────────┘
```

## 功能

| 特性 | 说明 |
|---|---|
| **能直连就直连** | UDP 打洞 + 路由器端口映射（UPnP / NAT-PMP / PCP）+ IPv6，同一内网的设备直接走内网 |
| **连不上自动中继** | 打洞失败时经服务器中继，切换过程中连接不断；可以部署多个中继节点，客户端自动选最近的 |
| **全程加密** | 基于 WireGuard，中继服务器看不到数据内容 |
| **MagicDNS** | 用 `nas.mesh`、`office-pc.mesh` 访问其他设备 |
| **子网路由** | 一台设备转发它所在的局域网，其他设备不装客户端也能被访问（NAS、打印机、路由器管理页） |
| **延迟检测** | 实时测量本机到任意设备的延迟、丢包和连接方式，也能看到其他设备之间（如 NAS → 公司电脑）的连接情况 |
| **自定义网段** | 在网页面板给自己的账号换一个虚拟网段，避开公司或家里的局域网 |
| **自建中继** | 在自己的服务器上一键部署中继节点，只给自己的设备用 |
| **消息中心** | 服务器公告显示在各客户端的消息中心，重要公告每台设备只弹出一次 |
| **开着代理也能用** | Clash 等代理开启 TUN 模式时，P2P 流量自动绕过代理 |
| **休眠、换网自动恢复** | 检测到休眠唤醒或网络变化后立即重新连接 |
| **一键更新** | 桌面客户端点“立即安装”即可（校验 SHA-256 后替换并自动重启），也可以开启自动更新 |

## 截图

<table>
  <tr>
    <td width="50%"><img src="docs/images/desktop.png" alt="桌面客户端"></td>
    <td width="50%"><img src="docs/images/desktop-latency.png" alt="延迟检测"></td>
  </tr>
  <tr>
    <td align="center">桌面客户端：本机状态、其他设备的连接方式和流量</td>
    <td align="center">延迟检测：本机到各设备，以及其他设备之间</td>
  </tr>
  <tr>
    <td><img src="docs/images/desktop-messages.png" alt="消息中心"></td>
    <td><img src="docs/images/desktop-dark.png" alt="深色模式"></td>
  </tr>
  <tr>
    <td align="center">消息中心</td>
    <td align="center">跟随系统的深色模式</td>
  </tr>
  <tr>
    <td><img src="docs/images/web-network.png" alt="网络设置"></td>
    <td><img src="docs/images/admin-overview.png" alt="管理后台"></td>
  </tr>
  <tr>
    <td align="center">网页面板：自定义网段、自建中继节点</td>
    <td align="center">管理后台：连接质量、账号、最近动态</td>
  </tr>
  <tr>
    <td><img src="docs/images/fnos.png" alt="飞牛 fnOS 应用"></td>
    <td><img src="docs/images/home.jpg" alt="官网首页"></td>
  </tr>
  <tr>
    <td align="center">飞牛 fnOS 应用：子网路由、设备列表</td>
    <td align="center">首页：按访客系统推荐下载、更新日志</td>
  </tr>
</table>

## 快速开始

1. 在 [mesh.5ibug.net](https://mesh.5ibug.net) 注册账号（或者[自己部署服务端](docs/self-hosting.md)）。
2. 在每台设备上安装客户端（见[下载](#下载)），点“在浏览器中登录”，在网页上核对授权码后批准。
3. 完成。在任意一台设备上用 `设备名.mesh` 或虚拟 IP 访问其他设备，例如：

   ```bash
   ssh macmini.mesh
   meshnet ping nas        # 看看到 nas 是直连还是中继、延迟多少
   ```

## 下载

官网 [mesh.5ibug.net](https://mesh.5ibug.net) 首页按访客系统推荐安装包；也可以在 [Releases](https://github.com/5ibug/meshnet/releases) 下载。

| 平台 | 安装包 | 说明 |
|---|---|---|
| macOS | [MeshNet-macos.dmg](https://mesh.5ibug.net/download/latest/darwin-dmg) | 打开后把 `MeshNet.app` 拖到“应用程序”（Intel 与 Apple 芯片通用，内含命令行 `meshnet`） |
| Windows | [x64 安装程序](https://mesh.5ibug.net/download/latest/windows-amd64-setup) · [ARM64 安装程序](https://mesh.5ibug.net/download/latest/windows-arm64-setup) | 安装到 `%LOCALAPPDATA%\Programs\MeshNet`，创建快捷方式并安装后台服务 |
| Windows 免安装 | [x64 zip](https://mesh.5ibug.net/download/latest/windows-amd64) · [ARM64 zip](https://mesh.5ibug.net/download/latest/windows-arm64) | 桌面客户端 `meshnet-gui.exe`、命令行 `meshnet.exe`、`wintun.dll` |
| Linux | [amd64](https://mesh.5ibug.net/download/latest/linux-amd64) · [arm64](https://mesh.5ibug.net/download/latest/linux-arm64) | 命令行和终端界面 |
| Android | [apk](https://mesh.5ibug.net/download/latest/android) | Android 8.0 及以上，已签名 |
| iOS | [ipa](https://mesh.5ibug.net/download/latest/ios) | iOS 16 及以上，未签名，需要自行签名（见下文） |
| 飞牛 fnOS | [x86 fpk](https://mesh.5ibug.net/download/latest/fnos-x86) · [arm fpk](https://mesh.5ibug.net/download/latest/fnos-arm) | 在 fnOS 应用中心手动安装 |
| 服务端 | `meshnet-server.tar.gz`（[Releases](https://github.com/5ibug/meshnet/releases/latest)） | `meshcontrol`（Linux amd64 / arm64）和一键安装脚本，见[自建服务端](docs/self-hosting.md) |

另有 `MeshNet-macos.zip`（同一个 `MeshNet.app` 的压缩包，供客户端自动更新使用）。手机和飞牛 fnOS 客户端在各自的仓库开发：[meshnet-ios](https://github.com/5ibug/meshnet-ios)、[meshnet-android](https://github.com/5ibug/meshnet-android)、[meshnet-fnos](https://github.com/5ibug/meshnet-fnos)，它们使用本仓库的 Go 核心。

> [!NOTE]
> macOS 版没有经过 Apple 公证，第一次打开（以及手动安装每个新版本后第一次打开）时系统会拦截：到“系统设置 → 隐私与安全性”点“仍要打开”。用客户端内的“立即安装”更新不会被拦截。
> Windows 安装程序同样没有代码签名，SmartScreen 可能提示“已保护你的电脑”，点“更多信息 → 仍要运行”。Windows 桌面客户端需要 WebView2 运行时（Windows 10 / 11 一般已自带）。

## 使用

### 桌面客户端

1. macOS 打开 `MeshNet-macos.dmg`，把 MeshNet 拖到右边的“应用程序”后打开；Windows 运行安装程序，安装完成后会自动打开，之后用桌面上的 MeshNet 快捷方式（也可以用免安装的压缩包，解压后双击 `meshnet-gui.exe`）。
2. 第一次打开时点“安装并启动后台服务”，输入管理员密码（Windows 为 UAC 确认；用 Windows 安装程序安装时已经装好）。后台服务负责创建虚拟网卡，开机自动启动。
3. 点“在浏览器中登录”，在网页上登录账号、核对授权码后批准本设备。

之后程序常驻菜单栏 / 托盘：图标显示是否已连接，菜单里可以连接、断开、查看设备并复制 IP。关闭窗口只是隐藏，退出窗口程序不影响后台服务。

窗口顶部的按钮依次是：延迟检测（本机到各设备实时测速，以及其他设备之间的连接情况）、消息中心（带未读数）、网络诊断、设置。设备列表里每台在线设备都可以点“测延迟”。设置里有“问题反馈”入口。

<details>
<summary>手动安装新版本</summary>

macOS 手动安装新版本时，先在菜单栏退出 MeshNet，再拖进去选择“替换”。新版本打开后发现后台服务还是旧版本，会自动更新后台服务（输入一次管理员密码）。

Windows 直接运行新版本的安装程序：它会关闭正在运行的 MeshNet、替换旧版本并更新后台服务；以前用压缩包解压在别处的旧版本，安装后可以删掉那个文件夹（“登录系统时启动”会自动改到新位置）。

</details>

### 终端界面与命令行

```bash
sudo meshnet install     # 安装为系统服务（开机自启）
sudo meshnet login       # 在浏览器中登录并批准本设备
meshnet tui              # 终端界面：状态、设备列表、连接方式
meshnet status           # 各设备是直连、中继还是空闲，延迟、流量（--json 输出给脚本）
meshnet ping nas         # 实时检测到 nas 的延迟、丢包和连接方式；不带参数时检测所有在线设备，并列出其他设备之间的连接
meshnet messages         # 消息中心：查看服务器发布的公告（--read 标记全部已读）
meshnet feedback         # 问题反馈
meshnet down / up        # 断开 / 重新连接
meshnet set --advertise-routes 192.168.1.0/24   # 转发本机所在的局域网（见下文）
sudo meshnet logout      # 把本设备从网络中移除
meshnet update           # 下载并安装最新版本，后台服务自动重启
meshnet set --auto-update=true                  # 发现新版本后自动安装
meshnet version          # 版本号，并检查是否有新版本
```

- 不安装服务也可以前台运行：`sudo meshnet up`，Ctrl+C 断开。
- 默认连接 `https://mesh.5ibug.net`，连接自建服务器用 `--server https://你的域名`。
- 没有浏览器的机器（服务器、NAS）可以用已有账号的密码登录：`sudo meshnet login --user 账号名`，按提示输入密码。
- 账号只能在网页上注册（服务端开放注册时），客户端只能登录。
- 终端界面里选中一台设备按 `p` 测延迟，`f` 打开问题反馈；有强制公告时显示在顶部，按 `m` 标记已读。

Linux 服务器一行安装：

```bash
curl -fL -o meshnet.tar.gz https://mesh.5ibug.net/download/latest/linux-amd64
tar xzf meshnet.tar.gz && sudo ./meshnet-linux-amd64/meshnet install && sudo meshnet login
```

| 系统 | 后台服务 | 程序位置 | 日志 |
|---|---|---|---|
| macOS | launchd `net.meshnet.client` | `/usr/local/bin/meshnet` | `/var/log/meshnet.log` |
| Linux | systemd `meshnet.service` | `/usr/local/bin/meshnet` | `journalctl -u meshnet -f` |
| Windows | 服务 `MeshNet` | `C:\Program Files\MeshNet\` | `%ProgramData%\MeshNet\meshnet.log` |

### 手机与 NAS

- **Android**：下载 apk 后打开安装（系统询问是否允许浏览器安装应用时选择允许）。第一次连接时系统会请求创建 VPN 连接，同意即可。
- **iOS**：ipa 没有签名，需要用付费的 Apple 开发者账号签名后安装：描述文件要开启 Network Extensions（Packet Tunnel）和 App Groups，签名时连同 `PlugIns` 里的 VPN 扩展一起签。免费 Apple ID 签名后能安装和登录，但无法连接，因为苹果只允许付费账号使用 VPN 扩展。详见 [meshnet-ios](https://github.com/5ibug/meshnet-ios)。
- **飞牛 fnOS**：需要 fnOS 1.1.3100 及以上，用 NAS 管理员账号在应用中心选择“手动安装”并上传 fpk（Intel / AMD 处理器选 x86，ARM 处理器选 arm）。安装包带飞牛开发者签名；如果提示“未经验证应用”，确认继续即可。安装后在 fnOS 桌面打开 MeshNet 登录，还可以一键把 NAS 所在的局域网共享给其他设备（子网路由）。详见 [meshnet-fnos](https://github.com/5ibug/meshnet-fnos)。

登录方式和桌面端一样：在网页上登录账号、核对授权码后批准本设备。

## 功能说明

### 延迟检测

客户端向对端的虚拟 IP 发 ICMP 探测包（由客户端自己混入隧道，不需要额外权限，手机上同样可用），测量往返延迟和丢包，并显示检测结束时的连接方式（局域网直连 / 直连 / 经哪个中继）。0.7.0 起的客户端在内核里直接回应探测包，不受对端系统防火墙影响（Windows 默认不回应 ping）；更早版本的对端由系统回应。隧道刚建立时先发一个不计入结果的探测包完成握手，避免第一个结果偏大。

其他设备之间的情况（B → C）来自 B 定期上报给服务器的连接状态：是否直连、直连延迟、经过的中继。

### 自定义网段

每个账号的设备默认使用 `10.88.0.0/16`。如果它和某台设备所在的局域网重叠，可以在网页面板“网络设置”里换成别的私网网段（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16` 或 `100.64.0.0/10` 内，掩码 /16 到 /24）。更换后每台设备保留在网段中的序号（如 `10.88.0.5` → `10.66.0.5`）；0.7.0 及以上版本的客户端几秒内自动换用新地址，旧版客户端需要断开后重新连接。用 MagicDNS 域名访问的不受影响。

### 自建中继节点

在网页面板“网络设置 → 我的中继节点”里点“添加节点”，填写名称、地址和 STUN 端口，再点“复制安装命令”，在自己的 Linux 服务器（systemd）上以 root 运行，节点就会自动安装并绑定到你的账号。有自建节点在线时，本账号的设备只使用自己的节点，主服务器的内置中继作为后备，不再使用公共节点；自建节点也只转发本账号设备的流量。每个账号最多 5 个节点。节点的安装、升级和证书与管理员部署的节点相同，见 [docs/self-hosting.md](docs/self-hosting.md#多个中继节点)。

### MagicDNS

同账号的设备可以用 `设备名.mesh` 访问，如 `ssh macmini.mesh`。中文设备名使用 punycode 形式（`meshnet status` 会显示）。客户端在虚拟网段倒数第二个地址（默认 `10.88.255.254`）上应答 DNS，只接管 `.mesh` 域名：macOS 写入 `/etc/resolver/mesh`，Linux 通过 systemd-resolved 只对虚拟网卡生效，Windows 添加 NRPT 策略。客户端退出时自动恢复；不想改动系统 DNS 用 `meshnet up --no-dns`。

### 子网路由

让同账号的设备经某台设备访问它所在的局域网，局域网里的设备不需要安装 MeshNet：

```bash
sudo meshnet set --advertise-routes 192.168.1.0/24   # 在局域网里的一台设备上执行，多个网段用逗号分隔
sudo meshnet set --advertise-routes ""               # 停止转发
sudo meshnet set --accept-routes=false               # 本机不使用其他设备转发的网段
```

桌面客户端在“子网路由”一行点“设置”即可。网段在网页面板的设备列表里点“批准转发”后才会生效（账号本人或管理员均可批准）。转发由客户端在用户态完成（TCP、UDP 和 ping），不需要开启系统的 IP 转发；其他设备会自动添加系统路由。与本机所在局域网重叠的网段不会被使用，避免本地访问绕远路。

## 自建服务端

服务端是单个程序 `meshcontrol`，包含账号与设备管理、网络信息下发、中继、网页（首页、用户面板、管理后台）。需要一台有公网 IP 的 Linux 服务器（systemd）和一个域名：

```bash
tar xzf meshnet-server.tar.gz && cd server
sudo MESH_ADMIN=你的用户名 bash install-server.sh --domain mesh.example.com   # 自动申请 Let's Encrypt 证书
```

<p align="center"><img src="docs/images/admin-messages.png" alt="管理后台：公告" width="800"></p>

接入 CDN、全部启动参数、管理后台、公告和多个中继节点见 [docs/self-hosting.md](docs/self-hosting.md)；发布新版本见 [docs/releasing.md](docs/releasing.md)。

## 工作原理

1. 客户端用一个 UDP 端口（IPv4 / IPv6 双栈）收发所有直连流量，分别经 IPv4、IPv6 询问 STUN 获知公网地址，并尝试向路由器申请端口映射；连同本机网卡地址（包括 IPv6 全局地址）一起作为候选地址上报，服务端下发给同账号的其他设备。
   国内家庭宽带大多有公网 IPv6：两端都有可用的 IPv6 时，即使 IPv4 都在对称型 NAT 后面也能直连。
2. 有流量时，向对端所有候选地址发加密的 Ping，同时经中继通知对端也向我们发 Ping。双方同时向外发包，大多数 NAT 就会放行。
3. 收到回应的地址即可直连，延迟最低的胜出；直连期间持续心跳，收不到回应就退回中继并重新打洞。
4. 每 5 秒检查网卡地址变化和休眠唤醒，一旦变化立即重连中继、重新探测、重新打洞。

## 参与开发

需要 Go 1.26 以上，端到端测试用用户态网络栈模拟设备，不需要 root：

```bash
./build.sh                # 在 macOS 上编译全部安装包
go test -race ./...       # 测试
```

编译说明和项目结构见 [docs/development.md](docs/development.md)。

相关仓库：

| 仓库 | 说明 |
|---|---|
| [meshnet-ios](https://github.com/5ibug/meshnet-ios) | iOS 客户端（SwiftUI + Packet Tunnel 扩展） |
| [meshnet-android](https://github.com/5ibug/meshnet-android) | Android 客户端 |
| [meshnet-fnos](https://github.com/5ibug/meshnet-fnos) | 飞牛 fnOS 应用 |

手机仓库用 `gomobile bind` 编译本仓库的 `mobile/` 得到网络核心，按发布的 tag 引用。

## 问题反馈

遇到问题或有建议，请到 [Issues](https://github.com/5ibug/meshnet/issues) 提交。各客户端（桌面、终端、手机、飞牛）都有“问题反馈”入口。附上 `meshnet doctor` 的输出（或桌面客户端“网络诊断”里复制的报告）能更快定位问题，报告里没有密码、密钥和公网 IP。

## 已知限制

- 双方都是对称型 NAT、路由器都不支持端口映射、且没有都可用的 IPv6 时无法直连，只能走中继。
- 只支持 IPv4 虚拟地址，子网路由也只支持 IPv4 网段。
- 服务端数据保存在单个 SQLite 文件中，只能单实例运行。中继节点不能替代主服务器：主服务器宕机时设备无法登录和同步网络信息。
- 中继节点只支持 Linux + systemd（amd64 / arm64）。
- 没有 Linux 桌面客户端；macOS / Windows 安装包没有代码签名，iOS 安装包需要用户自行签名。
- 飞牛 fnOS 应用目前只能在应用中心手动安装。
- 自动更新只校验服务器提供的 SHA-256，安装包本身没有签名，请务必让服务器使用 HTTPS。Linux 只更新命令行客户端。

## 许可证

[GNU General Public License v3.0](LICENSE)，并附加一条针对 Wintun 的例外（[LICENSE-EXCEPTION](LICENSE-EXCEPTION)）：允许与 Wintun 链接或组合后的作品一起分发。

依赖的第三方库（wireguard-go、Wails、Bubble Tea、golang.org/x 等）使用各自的 MIT / BSD / Apache-2.0 许可证；Windows 安装包附带的 `wintun.dll` 来自 [wintun.net](https://www.wintun.net)，按其预编译版本许可证原样分发。
