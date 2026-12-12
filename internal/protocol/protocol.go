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
// GET    /relay          升级为中继连接（Upgrade: meshnet-relay）
//
// 除 register 外，所有请求都带 Authorization: Bearer <设备令牌>。

type RegisterRequest struct {
	User     string     `json:"user"`
	Password string     `json:"password"`
	Hostname string     `json:"hostname"`
	OS       string     `json:"os"`
	NodeKey  key.Public `json:"node_key"`
}

type RegisterResponse struct {
	Token string `json:"token"`
	User  string `json:"user"` // 登录的账号（浏览器授权时客户端事先不知道）
	Self  Node   `json:"self"`
}

// AuthStartRequest 发起浏览器授权登录：客户端拿到授权码和网址，用户在网页上批准后，
// 客户端用 AuthPollRequest 轮询取回与 RegisterResponse 相同的登录结果。
type AuthStartRequest struct {
	Hostname string     `json:"hostname"`
	OS       string     `json:"os"`
	NodeKey  key.Public `json:"node_key"`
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
}

// NetMap 是客户端需要知道的全部网络信息。
type NetMap struct {
	// Version 在网络有任何变化时改变；客户端带上它做长轮询。
	Version int64        `json:"version"`
	Prefix  netip.Prefix `json:"prefix"`
	Self    Node         `json:"self"`
	Peers   []Node       `json:"peers"`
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
