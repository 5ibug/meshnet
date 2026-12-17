// Package protocol 定义客户端与控制面、中继之间的协议。
package protocol

import (
	"strings"

	"encoding/binary"
	"golang.org/x/net/idna"
	"net/netip"
	"time"

	"github.com/5ibug/meshnet/internal/key"
)

// ---------- 控制面 HTTP API ----------
//
// POST   /api/register   注册/登录设备，返回设备令牌
// GET    /api/netmap     获取网络地图（长轮询，?since=<版本号>）
// DELETE /api/device     注销本设备（退出登录）
// POST   /api/report     上报 P2P 候选地址与到各对端的连接方式
// POST   /api/relay-ticket 获取连接独立中继节点用的票据
// GET    /relay          升级为中继连接（Upgrade: meshnet-relay）
//
// 除 register 外，所有请求都带 Authorization: Bearer <设备令牌>。

// OS 是设备上报的系统。一般就是 Go 的 runtime.GOOS；在飞牛 fnOS 上运行的客户端报 "fnos"，
// 让网页把它显示成 NAS。
const OSFnOS = "fnos"

// ValidOS 报告 s 是否是认得的设备系统。
func ValidOS(s string) bool {
	switch s {
	case "darwin", "windows", "linux", "ios", "android", OSFnOS:
		return true
	}
	return false
}

type RegisterRequest struct {
	User     string     `json:"user"`
	Password string     `json:"password"`
	Hostname string     `json:"hostname"`
	OS       string     `json:"os"`
	NodeKey  key.Public `json:"node_key"`
	// MachineID 是机器标识（系统机器 ID 的 SHA-256，十六进制），重装客户端也不变；用于公告已读和设备统计。
	MachineID string `json:"machine_id,omitempty"`
}

type RegisterResponse struct {
	Token string `json:"token"`
	User  string `json:"user"` // 登录的账号（浏览器授权时客户端事先不知道）
	Self  Node   `json:"self"`
}

// AuthStartRequest 发起浏览器授权登录：客户端拿到授权码和网址，用户在网页上批准后，
// 客户端用 AuthPollRequest 轮询取回与 RegisterResponse 相同的登录结果。
type AuthStartRequest struct {
	Hostname  string     `json:"hostname"`
	OS        string     `json:"os"`
	NodeKey   key.Public `json:"node_key"`
	MachineID string     `json:"machine_id,omitempty"` // 见 RegisterRequest.MachineID
}

type AuthStartResponse struct {
	Code      string `json:"code"`       // 形如 ABCD-EFGH
	URL       string `json:"url"`        // 在浏览器中打开以批准登录
	ExpiresIn int    `json:"expires_in"` // 秒
	Interval  int    `json:"interval"`   // 建议的轮询间隔（秒）
}

// AuthPollRequest 的响应：202 等待批准；200 RegisterResponse；403 被拒绝；410 已过期。
type AuthPollRequest struct {
	Code    string     `json:"code"`
	NodeKey key.Public `json:"node_key"`
}

// MagicDNSSuffix 是 MagicDNS 的域名后缀：设备可以用"设备名.mesh"访问。
const MagicDNSSuffix = "mesh"

// MagicDNSIP 返回虚拟网段中保留给 MagicDNS 的地址（倒数第二个地址，如 10.88.255.254），不会分配给设备。
func MagicDNSIP(prefix netip.Prefix) netip.Addr {
	a := prefix.Masked().Addr().As4()
	host := uint32(1)<<(32-prefix.Bits()) - 1
	v := binary.BigEndian.Uint32(a[:]) | host
	binary.BigEndian.PutUint32(a[:], v-1)
	return netip.AddrFrom4(a)
}

// FQDN 返回设备在 MagicDNS 中的域名（ASCII / punycode 形式，如 mac-mini.mesh），
// 设备名无法转为域名时返回空。
func FQDN(name string) string {
	a, err := idna.Lookup.ToASCII(strings.ToLower(name))
	if err != nil || a == "" {
		return ""
	}
	return a + "." + MagicDNSSuffix
}

// Node 是网络中一台设备的公开信息。
type Node struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	OS       string     `json:"os"`
	NodeKey  key.Public `json:"node_key"`
	IP       netip.Addr `json:"ip"`
	Online   bool       `json:"online"`
	LastSeen time.Time  `json:"last_seen"`
	// Endpoints 是对端用于 P2P 直连的候选地址（局域网地址、STUN 得到的公网地址等），在线时才有值。
	Endpoints []netip.AddrPort `json:"endpoints,omitempty"`
	// Session 是对端客户端进程的会话 ID（每次启动随机生成，在线时才有值）。
	// 它变化说明对端重启过，本端需要丢弃旧的 WireGuard 会话、立即重新握手。
	Session string `json:"session,omitempty"`
	// Routes 是该设备转发的局域网网段（子网路由，已经账号主人批准）。
	// 其他设备访问这些网段时经它转发。
	Routes []netip.Prefix `json:"routes,omitempty"`
	// HomeRelay 是对端当前常驻的中继区域 ID（见 RelayRegion），发给它的中继包应优先走这个区域。
	// 0 或未知区域按 1（控制服务器内置中继）处理。旧版本客户端不上报，始终为 0。
	HomeRelay int `json:"home_relay,omitempty"`
}

// RelayRegion 是一个中继区域（一个中继节点）。
//
// 区域 1 是控制服务器内置的中继，所有客户端始终连着它（在线状态以它为准）；
// 其他区域是独立部署的 meshrelay 节点，客户端选延迟最低的一个作为常驻中继（home relay），
// 发包时走对端的常驻中继，连不上时退回区域 1。
type RelayRegion struct {
	ID   int    `json:"id"`
	Code string `json:"code"` // 简短代号，如 hk
	Name string `json:"name"` // 显示名，如 香港
	// URL 是中继节点地址，如 https://hk.mesh.example.com:8443。区域 1 为空，表示与控制服务器相同。
	URL string `json:"url,omitempty"`
	// TLSPin 是节点 TLS 证书公钥的指纹（"sha256/" + base64(SHA-256(SubjectPublicKeyInfo))）。
	// 节点使用自签证书，客户端只认这个指纹，不按证书机构校验。区域 1 为空（按系统根证书校验）。
	TLSPin string `json:"tls_pin,omitempty"`
	// STUNPort 是节点上 STUN 服务的 UDP 端口，0 表示没有。
	STUNPort int `json:"stun_port,omitempty"`
}

// RelayRegionControl 是控制服务器内置中继的区域 ID。
const RelayRegionControl = 1

// NetMap 是客户端需要知道的全部网络信息。
type NetMap struct {
	// Version 在网络有任何变化时改变；客户端带上它做长轮询。
	Version int64        `json:"version"`
	Prefix  netip.Prefix `json:"prefix"`
	Self    Node         `json:"self"`
	Peers   []Node       `json:"peers"`
	// Relays 是可用的中继区域（第一个总是区域 1）。旧版本服务端没有这个字段，客户端按只有区域 1 处理。
	Relays []RelayRegion `json:"relays,omitempty"`
}

// ReportRequest 是客户端定期上报的连接状态（POST /api/report）。
// Endpoints 变化时服务端会通知同账号的其他设备；Peers 只用于管理后台展示。
type ReportRequest struct {
	Endpoints []netip.AddrPort `json:"endpoints"`
	// NAT 描述本机 NAT 类型探测结果："none"（本机有公网 IP）、"easy"（端口不随目标变化）、"hard"（对称型）或空（未知）。
	NAT string `json:"nat,omitempty"`
	// IPv6 为 true 表示本机 IPv6 能连通公网（经 IPv6 询问 STUN 成功）。
	IPv6  bool         `json:"ipv6,omitempty"`
	Peers []PeerStatus `json:"peers,omitempty"`
	// PortMap 是路由器端口映射（如 "UPnP 1.2.3.4:41700"），没有时为空。
	PortMap string `json:"portmap,omitempty"`
	// Version 是客户端版本号。
	Version string `json:"version,omitempty"`
	// Routes 是本机申请转发的局域网网段（子网路由），需要账号主人在网页上批准后才生效。
	Routes []netip.Prefix `json:"routes,omitempty"`
	// HomeRelay 是本机当前常驻（已连上）的中继区域 ID。
	HomeRelay int `json:"home_relay,omitempty"`
	// RelayLatency 是本机到各中继区域的延迟（毫秒，键为区域 ID），只用于管理后台展示。
	RelayLatency map[int]float64 `json:"relay_latency,omitempty"`
	// OS 是本机系统（同 RegisterRequest.OS）。登录后系统标识变了（例如飞牛 fnOS 应用升级后开始报 "fnos"），
	// 服务端据此更新，不必重新登录。
	OS string `json:"os,omitempty"`
	// MachineID 见 RegisterRequest.MachineID。
	MachineID string `json:"machine_id,omitempty"`
}

// RelayTicketResponse 是 POST /api/relay-ticket 的响应：客户端用票据连接独立中继节点。
// 票据由控制服务器签名，中继节点离线验证，不需要访问控制服务器。
type RelayTicketResponse struct {
	Ticket  string    `json:"ticket"`
	Expires time.Time `json:"expires"`
}

// PeerStatus 是本机到某个对端的连接方式。
type PeerStatus struct {
	NodeKey   key.Public     `json:"node_key"`
	Direct    bool           `json:"direct"`
	Addr      netip.AddrPort `json:"addr,omitempty"`
	LatencyMs float64        `json:"latency_ms,omitempty"`
	// LossPct 是最近探测的丢包率（%）。丢包过多时 Direct 为 false（数据改走中继），但 Addr 仍是直连地址。
	LossPct float64 `json:"loss_pct,omitempty"`
	// Copies 是直连上每个数据包发送的份数（有丢包时多倍发包），1 份时省略。
	Copies int `json:"copies,omitempty"`
	// LAN 表示直连地址在本机所在的局域网内（私有地址，或与本机网卡同网段）。
	LAN bool `json:"lan,omitempty"`
	// Idle 表示长时间没有流量、已暂停探测。Direct 为 true 时 Direct 和 Addr 是空闲前的直连路径，有流量时会立即重新探测；
	// Direct 为 false 表示还没有直连过（或换网后），有流量时照常打洞。两种都不算走中继。
	Idle bool `json:"idle,omitempty"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

// ---------- 中继协议 ----------
//
// HTTP 升级后，双方使用如下帧格式：
//
//	[1 字节类型][4 字节大端长度][负载]
//
// 中继只看得到目标/来源公钥和 WireGuard 密文，无法解密内容。

const (
	RelayUpgradeProto = "meshnet-relay"
	// RelaySessionHeader 携带客户端进程的会话 ID。
	RelaySessionHeader = "Meshnet-Session"

	FrameSendPacket byte = 1 // 客户端→中继：负载 = 目标公钥(32) + 数据
	FrameRecvPacket byte = 2 // 中继→客户端：负载 = 来源公钥(32) + 数据
	FramePing       byte = 3
	FramePong       byte = 4

	FrameHeaderLen  = 5
	MaxFramePayload = 64 << 10
)

// RelayProbePath 用于测量到中继区域的延迟（GET，返回 204）。
const RelayProbePath = "/relay/probe"

// ---------- 中继节点（meshrelay）与控制服务器之间的协议 ----------
//
// POST /api/relay-node/join       用管理后台生成的一次性加入令牌换取节点凭据
// POST /api/relay-node/heartbeat  定期上报状态，取回区域配置、票据公钥和吊销列表
//
// heartbeat 带 Authorization: Relay <节点 ID>:<节点密钥>。

type RelayJoinRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

type RelayJoinResponse struct {
	ID     int         `json:"id"`
	Secret string      `json:"secret"`
	Region RelayRegion `json:"region"`
}

type RelayHeartbeatRequest struct {
	Version string `json:"version"`
	Arch    string `json:"arch,omitempty"` // 节点的 CPU 架构（amd64 / arm64），用于自动升级
	Clients int    `json:"clients"`        // 当前连接数
	// TLS 是节点当前使用的证书。
	TLS *RelayTLSStatus `json:"tls,omitempty"`
	// STUNPort 是正在监听的 STUN 端口（0 表示没有），STUNError 是监听失败的原因。
	STUNPort  int    `json:"stun_port,omitempty"`
	STUNError string `json:"stun_error,omitempty"`
	// UpdateError 是最近一次自动升级失败的原因。
	UpdateError string `json:"update_error,omitempty"`
	// Stats 是各设备经本节点转发的累计字节数（节点进程启动以来），键为设备公钥。
	Stats map[string]RelayStat `json:"stats,omitempty"`
}

type RelayStat struct {
	Sent     uint64 `json:"sent"`
	Received uint64 `json:"received"`
}

// RelayTLSStatus 描述节点的 TLS 证书。
type RelayTLSStatus struct {
	Mode      string    `json:"mode"` // self-signed（自签，自动续期）或 file（管理员自备的证书文件）
	Pin       string    `json:"pin"`
	Names     []string  `json:"names,omitempty"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
}

// RelayUpdate 告诉节点有新版本程序可以升级。
type RelayUpdate struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

type RelayHeartbeatResponse struct {
	Region RelayRegion `json:"region"`
	// Enabled 为 false 表示节点已在管理后台停用：不再下发给客户端，节点可以继续运行。
	Enabled bool `json:"enabled"`
	// TicketKey 是验证客户端票据用的 Ed25519 公钥（base64）。
	TicketKey string `json:"ticket_key"`
	// Revoked 是最近被注销 / 停用的设备：在 Time 之前签发的票据一律无效，已有连接要断开。
	Revoked []RelayRevocation `json:"revoked,omitempty"`
	// Update 不为空时节点应升级到这个版本（下载、校验后替换自身并重启）。
	Update *RelayUpdate `json:"update,omitempty"`
	// User 不为空时这是用户自建的节点：只接受该账号设备的票据。
	User string `json:"user,omitempty"`
}

type RelayRevocation struct {
	NodeKey key.Public `json:"node_key"`
	Time    time.Time  `json:"time"`
}
