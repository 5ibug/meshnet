# MeshNet

把分散在各处的电脑连成一个私有局域网。同一个账号下的设备会自动组网，每台设备有固定的虚拟 IP（默认 `10.88.x.x`，每个账号可以自定义网段）和名字（`设备名.mesh`），远程桌面、SSH、文件共享等任何程序都能直接用。

- **能直连就直连**：UDP 打洞 + 路由器端口映射（UPnP / NAT-PMP / PCP），同一内网的设备直接走内网
- **连不上自动中继**：打洞失败时经服务器中继，切换过程中连接不断
- **全程加密**：基于 WireGuard，中继服务器看不到数据内容
- **MagicDNS**：用 `nas.mesh`、`office-pc.mesh` 访问其他设备
- **子网路由**：一台设备转发它所在的局域网，其他设备不装客户端也能被访问（NAS、打印机、路由器管理页）
- **开着代理也能用**：Clash 等代理开启 TUN 模式时，P2P 流量自动绕过代理
- **休眠、换网自动恢复**：检测到休眠唤醒或网络变化后立即重新连接
- **一眼看清连接方式**：每台设备显示直连（局域网或公网）、中继，或者没有流量时的“空闲”，以及延迟和丢包
- **延迟检测**：实时测量本机到任意一台设备的延迟、丢包和连接方式，也能看到其他设备之间（如 NAS → 公司电脑）的连接情况
- **自定义网段、自建中继**：在网页面板里给自己的账号换一个虚拟网段（避开公司或家里的局域网），或者在自己的服务器上一键部署中继节点，只给自己的设备用
- **消息中心**：服务器发布的公告在各客户端的消息中心显示，重要公告每台设备只弹出一次
- **各平台都能用**：桌面客户端（macOS / Windows）、终端界面和命令行（macOS / Windows / Linux）、手机（iOS / Android）、飞牛 fnOS 应用
- **一键更新**：服务端发布新版本后，桌面客户端点“立即安装”即可（校验 SHA-256 后替换并自动重启），也可以开启自动更新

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

## 下载

- 默认服务器 [mesh.5ibug.net](https://mesh.5ibug.net) 的首页提供各平台安装包，注册账号也在那里。
- 也可以在本仓库的 Releases 页面下载，或者[自己部署服务端](#自建服务端)。

| 安装包 | 内容 |
|---|---|
| `MeshNet-macos.dmg` | macOS 安装镜像：打开后把 `MeshNet.app` 拖到“应用程序”（Intel 与 Apple 芯片通用，内含命令行 `meshnet`） |
| `MeshNet-macos.zip` | 同一个 `MeshNet.app` 的压缩包，供客户端自动更新使用 |
| `MeshNet-Setup-windows-amd64.exe` / `-arm64.exe` | Windows 安装程序：安装到当前用户的 `%LOCALAPPDATA%\Programs\MeshNet`，创建桌面和开始菜单快捷方式（打开桌面客户端），安装后台服务，可在“应用和功能”里卸载 |
| `meshnet-windows-amd64.zip` / `-arm64.zip` | Windows 免安装版：桌面客户端 `meshnet-gui.exe`、命令行 `meshnet.exe`、`wintun.dll`（客户端自动更新也用它） |
| `meshnet-linux-amd64.tar.gz` / `-arm64.tar.gz` | Linux 命令行（含终端界面） |
| `meshnet-server.tar.gz` | 服务端 `meshcontrol`（Linux amd64 / arm64）和一键安装脚本 |
| `MeshNet-<版本>.apk` | Android 安装包（Android 8.0 及以上，已签名，arm64 / x86_64） |
| `MeshNet-ios.ipa` | iOS 安装包（iOS 16 及以上，未签名，需要自行签名，见下文） |
| `MeshNet-fnos-<版本>-x86.fpk` / `-arm.fpk` | 飞牛 fnOS 应用，在 fnOS 应用中心手动安装 |

手机和飞牛 fnOS 客户端在各自的仓库开发，安装包也在各自仓库的 Releases 发布：[meshnet-ios](https://github.com/5ibug/meshnet-ios)、[meshnet-android](https://github.com/5ibug/meshnet-android)、[meshnet-fnos](https://github.com/5ibug/meshnet-fnos)。它们使用本仓库的 Go 核心，官网首页同样提供下载。

macOS 版没有经过 Apple 公证，第一次打开（以及手动安装每个新版本后第一次打开）时系统会拦截：到“系统设置 → 隐私与安全性”点“仍要打开”。用客户端内的“立即安装”更新不会被拦截。Windows 安装程序同样没有代码签名，下载后运行时 SmartScreen 可能提示“已保护你的电脑”，点“更多信息 → 仍要运行”。Windows 桌面客户端需要 WebView2 运行时（Windows 10 / 11 一般已自带）。

## 使用

### 桌面客户端

1. macOS 打开 `MeshNet-macos.dmg`，把 MeshNet 拖到右边的“应用程序”后打开；Windows 运行 `MeshNet-Setup-windows-amd64.exe`，安装完成后会自动打开，之后用桌面上的 MeshNet 快捷方式（也可以用免安装的压缩包，解压后双击 `meshnet-gui.exe`）。
   macOS 手动安装新版本时，先在菜单栏退出 MeshNet，再拖进去选择“替换”。新版本打开后发现后台服务还是旧版本，会自动更新后台服务（输入一次管理员密码）。Windows 直接运行新版本的安装程序：它会关闭正在运行的 MeshNet、替换旧版本并更新后台服务；以前用压缩包解压在别处的旧版本，安装后可以删掉那个文件夹（“登录系统时启动”会自动改到新位置）。
2. 第一次打开时点“安装并启动后台服务”，输入管理员密码（Windows 为 UAC 确认；用 Windows 安装程序安装时已经装好）。后台服务负责创建虚拟网卡，开机自动启动。
3. 点“在浏览器中登录”，在网页上登录账号、核对授权码后批准本设备。

之后程序常驻菜单栏 / 托盘：图标显示是否已连接，菜单里可以连接、断开、查看设备并复制 IP。关闭窗口只是隐藏，退出窗口程序不影响后台服务。

窗口顶部的按钮：延迟检测（本机到各设备实时测速，以及其他设备之间的连接情况）、消息中心（带未读数）、网络诊断、设置。设备列表里每台在线设备都可以点“测延迟”。设置里有“问题反馈”入口。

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
- **飞牛 fnOS**：需要 fnOS 1.1.3100 及以上，用 NAS 管理员账号在应用中心选择“手动安装”并上传 fpk（Intel / AMD 处理器选 x86，ARM 处理器选 arm）。安装包带飞牛开发者签名；如果提示“未经验证应用”，确认继续即可。安装后在 fnOS 桌面打开 MeshNet 登录，还可以一键把 NAS 所在的局域网共享给其他设备（子网路由）。以前用命令行装过 MeshNet 的 NAS，先运行 `sudo meshnet uninstall` 卸载；装过旧包名（2026-12-15 之前下载的）飞牛安装包的，先在应用中心卸载旧的 MeshNet，再装新包并重新登录。

登录方式和桌面端一样：在网页上登录账号、核对授权码后批准本设备。

### 延迟检测

客户端向对端的虚拟 IP 发 ICMP 探测包（由客户端自己混入隧道，不需要额外权限，手机上同样可用），测量往返延迟和丢包，并显示检测结束时的连接方式（局域网直连 / 直连 / 经哪个中继）。0.7.0 起的客户端在内核里直接回应探测包，不受对端系统防火墙影响（Windows 默认不回应 ping）；更早版本的对端由系统回应。隧道刚建立时先发一个不计入结果的探测包完成握手，避免第一个结果偏大。

其他设备之间的情况（B → C）来自 B 定期上报给服务器的连接状态：是否直连、直连延迟、经过的中继。

### 自定义网段

每个账号的设备默认使用 `10.88.0.0/16`。如果它和某台设备所在的局域网重叠，可以在网页面板“网络设置”里换成别的私网网段（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16` 或 `100.64.0.0/10` 内，掩码 /16 到 /24）。更换后每台设备保留在网段中的序号（如 `10.88.0.5` → `10.66.0.5`）；0.7.0 及以上版本的客户端几秒内自动换用新地址，旧版客户端需要断开后重新连接。用 MagicDNS 域名访问的不受影响。

### 自建中继节点

在网页面板“网络设置 → 我的中继节点”里添加节点（名称、地址、STUN 端口），复制页面给出的安装命令，在自己的 Linux 服务器（systemd）上以 root 运行，节点就会自动安装并绑定到你的账号。有自建节点在线时，本账号的设备只使用自己的节点，主服务器的内置中继作为后备，不再使用公共节点；自建节点也只转发本账号设备的流量。每个账号最多 5 个节点。节点的安装、升级和证书与管理员部署的节点相同，见[多个中继节点](#多个中继节点)。

### 问题反馈

遇到问题或有建议，请到 [Issues](https://github.com/5ibug/meshnet/issues) 提交。各客户端（桌面、终端、手机、飞牛）都有“问题反馈”入口。附上 `meshnet doctor` 的输出（或桌面客户端“网络诊断”里复制的报告）能更快定位问题，报告里没有密码、密钥和公网 IP。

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

服务端是单个程序 `meshcontrol`，包含账号与设备管理、网络信息下发、中继、网页（首页、用户面板、管理后台）。需要一台有公网 IP 的 Linux 服务器（systemd）和一个域名。

```bash
tar xzf meshnet-server.tar.gz && cd server

# 域名直接解析到本机：自动申请 Let's Encrypt 证书
sudo MESH_ADMIN=你的用户名 bash install-server.sh --domain mesh.example.com

# 或者域名接入 CDN：HTTPS 由 CDN 提供，服务端以 HTTP 回源（默认 80 端口）
sudo MESH_ADMIN=你的用户名 bash install-server.sh --cdn mesh.example.com 80
```

`MESH_ADMIN` 指定的账号可以登录管理后台 `/admin/`。管理员身份在服务启动时授予已存在的账号：安装后先在用户面板 `/user/` 注册这个账号，再执行 `sudo systemctl restart meshcontrol`。CDN 需要支持 WebSocket / HTTP 升级、所有路径不缓存、回源读超时不少于 30 秒。

服务器防火墙 / 安全组需要放行 TCP 80、443。客户端的 P2P 端口是 UDP 41700（被占用时随机），有公网 IP 的客户端放行它可以让更多设备直连。

| 参数 | 默认 | 说明 |
|---|---|---|
| `-domain` | 空 | 服务器域名；设置后监听 443（HTTPS）和 80，自动申请证书 |
| `-listen` | `:8080` | 未设置 `-domain` 时的 HTTP 监听地址 |
| `-public-url` | 空 | 对外访问地址（如 `https://mesh.example.com`），经 CDN 以 HTTP 回源时设置 |
| `-data` | `meshcontrol.db` | SQLite 数据库（账号、设备、版本）；旧版 `.json` 数据文件首次启动时自动导入 |
| `-release-dir` | 数据文件目录下的 `releases/` | 管理后台上传的安装包保存位置 |
| `-prefix` | `10.88.0.0/16` | 虚拟网段 |
| `-signup` | `true` | 是否允许在网页上注册账号（初始值，之后以管理后台的设置为准） |
| `-admin` | 空 | 首次部署时的管理员账号，逗号分隔；只在还没有管理员时生效（这个名字在网页上注册即成为管理员），之后在管理后台增删管理员 |
| `-client-ip-header` | 空 | CDN 回源时携带真实客户端地址的请求头（阿里云 ESA 为 `Ali-Real-Client-Ip`，需在“托管转换”中开启），用于登录限速；为空时取 `X-Forwarded-For` 最后一项 |
| `-max-devices` | `100` | 每个账号最多登记的设备数，负数不限 |
| `-allow-public-routes` | `false` | 允许子网路由转发公网网段；默认只允许 `10/8`、`172.16/12`、`192.168/16`、`100.64/10` |
| `-tls-cert` / `-tls-key` | 空 | 使用自备证书 |
| `-relay-bin-dir` | `/usr/local/share/meshnet` | 供中继节点下载的 `meshrelay-linux-{amd64,arm64}`（安装脚本自动放好） |

公网使用务必走 HTTPS，否则登录密码会以明文传输。WireGuard 数据本身始终端到端加密。

网页入口：`/` 首页（介绍、按访客系统推荐下载、更新日志），`/user/` 用户面板（注册、批准设备登录、管理自己的设备、自定义网段、自建中继节点），`/admin/` 管理后台（账号、设备、中继节点、公告、版本发布、设置）。

管理员在后台“公告”页发布消息：**普通消息**只显示在客户端的消息中心；**强制公告**在每台设备第一次收到时弹窗显示，用户确认后不再弹出。已读状态按机器记录（客户端上报本机系统机器 ID 加盐后的哈希，不上传原始值），同一台电脑重装客户端、重新登录也不会再次弹出；后台显示每条公告的已读机器数。

### 多个中继节点

服务端自带一个中继。设备分布在多个地区（例如有的在海外）时，可以在离它们近的地方再部署独立中继节点 `meshrelay`，打洞失败的设备之间的流量就不必绕到主服务器。管理员添加的节点是公共节点，供所有没有自建节点的账号使用；用户也可以在自己的面板里部署只给自己用的节点（见[自建中继节点](#自建中继节点)），后台节点列表会标出所属账号。

1. 准备一台 Linux 服务器（systemd），把一个域名（如 `hk.mesh.example.com`）A 记录解析到它（也可以直接用 IP）。
2. 在管理后台"中继"页添加节点：代号（如 `hk`）、名称（如 `香港`）、地址（如 `https://hk.mesh.example.com:8443`，端口任选，不写为 443）、STUN 端口（UDP，默认 3478，填 0 不提供）。
3. 安全组放行这两个端口，然后复制页面给出的加入命令，在节点服务器上以 root 运行：

   ```bash
   curl -fsSL https://mesh.example.com/relay/install.sh | sudo bash -s -- --join <加入令牌>
   ```

   脚本从主服务器下载 `meshrelay`、校验 SHA-256、加入、放行本机防火墙并注册为系统服务。几秒后节点在后台显示为在线。

之后不需要再登录节点服务器：

- **配置**：改名称、地址、端口、STUN 端口，停用、删除，都在管理后台完成。改端口后节点在 30 秒内自动重启并改用新端口（安全组要先放行新端口）。
- **升级**：节点程序随服务端安装包一起发布。服务端升级后，各节点在下一次心跳时发现新版本，自动下载、校验 SHA-256、试运行、替换自身并重启。后台显示每个节点的版本和升级状态。
- **证书**：节点使用自签证书，私钥保存在 `/var/lib/meshrelay`，证书到期前 30 天自动续签（私钥不变，指纹不变）。主服务器把证书公钥指纹随网络信息下发给客户端，客户端只认这个指纹，所以不需要证书机构，也不需要开放 80 / 443。后台显示证书类型、有效期和指纹。也可以用 `meshrelay run -tls-cert … -tls-key …` 指定自己的证书文件，文件更新后自动加载。
- **STUN**：节点在 UDP 端口上提供 STUN 服务，客户端用它和内置的公共 STUN 服务器一起探测自己的公网地址，海外设备打洞更稳定。

节点不保存任何账号数据：客户端用主服务器签发的票据（6 小时有效，Ed25519 签名）连接节点，节点每 30 秒向主服务器发心跳，取回配置、升级信息和已注销设备的列表。

客户端每 5 分钟（以及网络变化时）测量到各节点的延迟，选最快的一个常驻；数据发往对端常驻的节点，连不上时退回主服务器的中继。所有设备始终连着主服务器，旧版本客户端不受影响。`meshnet status` 会显示常驻节点和各节点延迟。国内服务器的 80 / 443 端口要求域名已备案，节点使用其他端口时一般不受影响。

## 发布新版本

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

## 从源码编译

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

## P2P 直连如何工作

1. 客户端用一个 UDP 端口（IPv4 / IPv6 双栈）收发所有直连流量，分别经 IPv4、IPv6 询问 STUN 获知公网地址，并尝试向路由器申请端口映射；连同本机网卡地址（包括 IPv6 全局地址）一起作为候选地址上报，服务端下发给同账号的其他设备。
   国内家庭宽带大多有公网 IPv6：两端都有可用的 IPv6 时，即使 IPv4 都在对称型 NAT 后面也能直连。
2. 有流量时，向对端所有候选地址发加密的 Ping，同时经中继通知对端也向我们发 Ping。双方同时向外发包，大多数 NAT 就会放行。
3. 收到回应的地址即可直连，延迟最低的胜出；直连期间持续心跳，收不到回应就退回中继并重新打洞。
4. 每 5 秒检查网卡地址变化和休眠唤醒，一旦变化立即重连中继、重新探测、重新打洞。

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
