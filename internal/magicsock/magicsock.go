// Package magicsock 是 WireGuard 的"网络层"：对每个对端自动选择 P2P 直连（UDP）或中继。
//
// 一个 UDP 端口同时承载三种包：WireGuard 密文、STUN 响应、disco 路径探测消息。
// 对每个对端：
//   - 有流量时，向对方所有候选地址发 disco Ping，同时经中继发 CallMeMaybe 让对方也向我们发 Ping，
//     两边同时向外发包即可在大多数 NAT 上"打洞"；
//   - 收到 Pong 的地址即可直连，延迟最低者胜出；之后每 3 秒发一次心跳 Ping，
//     超过 trustDuration 没有 Pong 就判定直连失效，自动退回中继并重新探测；
//   - WireGuard 本身只看到一个以对端公钥标识的 endpoint，路径切换对它透明，不会中断会话。
package magicsock

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/conn"

	"github.com/5ibug/meshnet/internal/disco"
	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/portmap"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
	"github.com/5ibug/meshnet/internal/stun"
)

// DefaultPort 是默认 UDP 端口；被占用时随机选择。
const DefaultPort = 41700

// DefaultSTUNServers 优先使用国内可访问的公共 STUN 服务。
// 每个服务器都会分别用 IPv4 和 IPv6 询问（没有 IPv6 地址的服务器只问 IPv4）。
var DefaultSTUNServers = []string{
	"stun.miwifi.com:3478",
	"stun.chat.bilibili.com:3478",
	"stun.cloudflare.com:3478",
	"stun.l.google.com:19302",
}

const (
	tickInterval      = 500 * time.Millisecond
	heartbeatInterval = 2 * time.Second         // 直连期间的心跳 Ping 间隔（同时维持 NAT 映射）
	trustDuration     = 6500 * time.Millisecond // 最近一次 Pong 之后多久内认为直连可用（容忍连续丢 2 个心跳）
	upgradeInterval   = 30 * time.Second        // 已直连时，多久重新探测一次更优路径（如同一局域网）
	maxDiscoInterval  = 30 * time.Second        // 打洞失败后的最大重试间隔
	activeTimeout     = 45 * time.Second        // 多久没有流量就停止探测与心跳（省电、省流量）
	minPingGap        = 500 * time.Millisecond
	pingTimeout       = 5 * time.Second
	probeLossTimeout  = 2 * time.Second // 质量统计中，多久收不到 Pong 记为丢失
	learnedTTL        = 2 * time.Minute
	observedTTL       = 10 * time.Minute
	maxEndpoints      = 24 // 与控制面保存的上限一致
	maxCandidates     = 32
	maxLocalV6        = 8 // IPv6 全局地址最多取几个（同一网卡常有稳定地址 + 若干临时地址）
)

// 默认不作为候选地址的网段：代理软件的 fake-ip 网段、运营商级 NAT / Tailscale 网段、
// IPv6 唯一本地地址（ULA，代理软件的 TUN 网卡和 fake-ip 也常用这一段）。
var defaultExcludes = []netip.Prefix{
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

// Relay 是经中继收发包的接口（relay.Client 或 relay.Manager）。
type Relay interface {
	Send(dst key.Public, pkt []byte) error
	Recv() <-chan relay.Packet
}

type Options struct {
	PrivateKey key.Private
	Relay      Relay
	// ListenAddr 是 UDP 监听地址，默认 ":41700"（被占用时改用随机端口）。
	// 指定具体 IP 时，本机候选地址只有这一个（测试用）。
	ListenAddr string
	// STUNServers 为 nil 时使用 DefaultSTUNServers。
	STUNServers []string
	DisableSTUN bool
	// DisableDirect 完全不使用 UDP 直连，只走中继（相当于旧版客户端）。
	DisableDirect bool
	// DisablePortMap 不向路由器申请端口映射（UPnP / NAT-PMP / PCP）。指定 ListenAddr 时也不申请。
	DisablePortMap bool
	// ExcludePrefixes 中的地址不会作为候选地址（例如虚拟网段本身）。
	ExcludePrefixes []netip.Prefix
	// OnChange 在本机候选地址或任一对端的连接方式变化时调用（不会在持锁时调用）。
	OnChange func()
	// LocalAddrs 返回本机各网卡的地址（带网段长度，如 192.168.1.5/24），为空时枚举系统网卡。
	// 系统不允许枚举网卡时（Android 11 起）由宿主提供；设置后也不再检测、绑定物理网卡。
	LocalAddrs func() ([]netip.Prefix, error)
	Logf       func(format string, args ...any)
}

// Conn 管理 UDP 套接字、对端路径状态，并通过 Bind() 提供给 wireguard-go。
type Conn struct {
	opts  Options
	priv  key.Private
	self  key.Public
	rc    Relay
	pconn *net.UDPConn // DisableDirect 时为 nil
	port  uint16

	udpRecv  chan relay.Packet
	done     chan struct{}
	closeOne sync.Once
	blockUDP atomic.Bool   // 测试用：模拟 UDP 被阻断
	udpLoss  atomic.Uint32 // 测试用：随机丢包率（百万分比）

	mu          sync.Mutex
	bindClosed  chan struct{} // nil 表示 Bind 未打开
	peers       map[key.Public]*peer
	byAddr      map[netip.AddrPort]key.Public // 已通过 disco 验证的地址 → 对端
	localEPs    []netip.AddrPort
	lanPrefixes []netip.Prefix   // 本机各网卡所在网段：对端地址落在其中即为同一局域网
	stunEPs     []netip.AddrPort // STUN 看到的公网地址（IPv4 与 IPv6）
	nat         string
	ipv6        bool                         // 经 IPv6 询问 STUN 成功：本机 IPv6 能连通公网
	observed    map[netip.AddrPort]time.Time // 对端 Pong 告诉我们的"本机公网地址"
	boundIf     int                          // 绑定的物理网卡（0 表示未绑定）
	stunPending map[stun.TxID]chan netip.AddrPort
	extraSTUN   []string        // 中继节点提供的 STUN 服务器（随网络地图更新）
	pm          *portmap.Client // 端口映射（未启用时为 nil）
	pmEP        netip.AddrPort  // 端口映射得到的公网地址
	pmDesc      string

	relayRecv sync.Map // key.Public → *atomic.Int64：最近一次经中继收到该对端数据的时间（UnixNano）
}

type peer struct {
	key    key.Public
	name   string
	shared [32]byte

	endpoints []netip.AddrPort             // 控制面下发的候选地址
	cmm       []netip.AddrPort             // 对端经 CallMeMaybe 告知的候选地址
	learned   map[netip.AddrPort]time.Time // 收到过对端 Ping 的来源地址

	best        netip.AddrPort // 当前直连地址（无效表示走中继）
	bestLatency time.Duration
	bestUntil   time.Time

	// 空闲：长时间没有流量时停止心跳，直连随之过期，但路径大概率仍然可用。
	// idleAddr 记住过期前的直连地址（状态显示为"直连（空闲）"），有流量时先探测它；
	// resumeAt 是空闲后重新有流量的时间，此后一段时间仍未打通才算真正改走中继。
	idleAddr netip.AddrPort
	resumeAt time.Time

	pending    map[[disco.TxIDLen]byte]pendingPing
	lastPingTo map[netip.AddrPort]time.Time

	lastSend      time.Time
	lastHeartbeat time.Time
	lastFullPing  time.Time
	discoInterval time.Duration

	// 直连质量：最近若干次向 qualAddr 发出的探测是否收到 Pong
	qualAddr netip.AddrPort
	probes   []bool
	degraded bool // 丢包过多，数据暂时改走中继（仍持续探测）
	goodRun  int  // 质量差期间连续成功的探测次数
	copies   int  // 直连上每个数据包发几份（0 或 1 表示一份）
}

type pendingPing struct {
	addr   netip.AddrPort
	sent   time.Time
	missed bool // 已按超时计为一次丢失（之后迟到的 Pong 只刷新信任，不再计入质量）
}

func (p *peer) directLocked(now time.Time) bool { return p.best.IsValid() && now.Before(p.bestUntil) }

// useDirectLocked：直连可用且质量合格时，数据才走直连。
func (p *peer) useDirectLocked(now time.Time) bool { return p.directLocked(now) && !p.degraded }

const (
	qualWindow     = 20 // 统计最近多少次探测
	qualMinSamples = 10
	qualRecoverRun = 10 // 质量差改走中继后，连续成功这么多次才改回直连
)

// copiesFor 按丢包率决定每个数据包在直连上发几份（多倍发包）。
// 丢包大多是零散的单个包，发两份时两份都丢的概率约为丢包率的平方（15% → 约 2%），
// 重复的包由 WireGuard 的防重放机制自动丢弃。
func copiesFor(lost, n int) int {
	if n < qualMinSamples {
		return 1
	}
	switch rate := float64(lost) / float64(n); {
	case rate < 0.03:
		return 1
	case rate < 0.2:
		return 2
	default:
		return 3
	}
}

// lossLocked 返回最近探测的丢失次数与样本数。
func (p *peer) lossLocked() (lost, n int) {
	for _, ok := range p.probes {
		if !ok {
			lost++
		}
	}
	return lost, len(p.probes)
}

// recordProbeLocked 记录一次对当前直连地址的探测结果，返回质量状态（发包份数或是否改走中继）是否变化。
func (p *peer) recordProbeLocked(addr netip.AddrPort, ok bool) (changed bool) {
	if addr != p.qualAddr {
		p.qualAddr, p.probes, p.degraded, p.goodRun, p.copies = addr, nil, false, 0, 1
	}
	p.probes = append(p.probes, ok)
	if len(p.probes) > qualWindow {
		p.probes = p.probes[len(p.probes)-qualWindow:]
	}
	if p.degraded {
		if !ok {
			p.goodRun = 0
			return false
		}
		if p.goodRun++; p.goodRun >= qualRecoverRun {
			// 只保留这段连续成功的记录：否则窗口里的旧丢包再加一次新丢包就会立刻又判为质量差
			p.degraded, p.goodRun, p.copies = false, 0, 1
			p.probes = slices.Clone(p.probes[len(p.probes)-qualRecoverRun:])
			return true
		}
		return false
	}
	lost, n := p.lossLocked()
	// 丢包过半：多倍发包也救不回来，改走中继
	if n >= qualMinSamples && lost*2 > n {
		p.degraded, p.goodRun = true, 0
		return true
	}
	// 份数在 2、3 之间调整不算"变化"（不刷日志）；只有在 1 份与多份之间切换才通知
	c := copiesFor(lost, n)
	changed = (c > 1) != (p.copies > 1)
	p.copies = c
	return changed
}

// New 打开 UDP 端口并开始后台处理。调用方需在结束时调用 Close。
func New(o Options) (*Conn, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.STUNServers == nil {
		o.STUNServers = DefaultSTUNServers
	}
	o.ExcludePrefixes = append(slices.Clone(o.ExcludePrefixes), defaultExcludes...)
	c := &Conn{
		opts:        o,
		priv:        o.PrivateKey,
		self:        o.PrivateKey.Public(),
		rc:          o.Relay,
		udpRecv:     make(chan relay.Packet, 1024),
		done:        make(chan struct{}),
		peers:       map[key.Public]*peer{},
		byAddr:      map[netip.AddrPort]key.Public{},
		observed:    map[netip.AddrPort]time.Time{},
		stunPending: map[stun.TxID]chan netip.AddrPort{},
	}
	if !o.DisableDirect {
		pc, err := listenUDP(o.ListenAddr)
		if err != nil {
			return nil, fmt.Errorf("打开 UDP 端口失败: %w", err)
		}
		// 加大收发缓冲：Windows 默认只有 64KB，突发流量（尤其多倍发包时）容易在本机就被丢弃
		pc.SetReadBuffer(4 << 20)
		pc.SetWriteBuffer(4 << 20)
		c.pconn = pc
		c.port = uint16(pc.LocalAddr().(*net.UDPAddr).Port)
		go c.readLoop()
		if o.ListenAddr == "" && !o.DisablePortMap {
			c.pm = &portmap.Client{Logf: o.Logf}
		}
	}
	go c.timerLoop()
	return c, nil
}

func listenUDP(addr string) (*net.UDPConn, error) {
	if addr != "" {
		ua, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			return nil, err
		}
		return net.ListenUDP("udp", ua)
	}
	if pc, err := net.ListenUDP("udp", &net.UDPAddr{Port: DefaultPort}); err == nil {
		return pc, nil
	}
	return net.ListenUDP("udp", &net.UDPAddr{})
}

// Port 返回 UDP 端口（DisableDirect 时为 0）。
func (c *Conn) Port() uint16 { return c.port }

// SetBlockUDP 仅用于测试：丢弃所有 UDP 收发，模拟直连路径突然失效。
func (c *Conn) SetBlockUDP(b bool) { c.blockUDP.Store(b) }

// SetUDPLoss 仅用于测试：按比例随机丢弃 UDP 收发的包，模拟丢包严重的线路。
func (c *Conn) SetUDPLoss(rate float64) { c.udpLoss.Store(uint32(rate * 1e6)) }

func (c *Conn) dropUDP() bool {
	if c.blockUDP.Load() {
		return true
	}
	l := c.udpLoss.Load()
	return l > 0 && rand.Uint32N(1e6) < l
}

func (c *Conn) Close() error {
	c.closeOne.Do(func() {
		close(c.done)
		if c.pconn != nil {
			c.pconn.Close()
		}
		if c.pm != nil {
			c.pm.Close() // 删除路由器上的映射
		}
	})
	return nil
}

func (c *Conn) changed() {
	if c.opts.OnChange != nil {
		c.opts.OnChange()
	}
}

// ---------- 对端 ----------

// SetPeers 用网络地图更新对端列表（只保留在线对端的路径状态）。
func (c *Conn) SetPeers(nodes []protocol.Node) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[key.Public]bool{}
	for _, n := range nodes {
		if !n.Online {
			continue
		}
		seen[n.NodeKey] = true
		p := c.peers[n.NodeKey]
		if p == nil {
			shared, err := disco.SharedKey(c.priv, n.NodeKey)
			if err != nil {
				continue
			}
			p = &peer{
				key:        n.NodeKey,
				shared:     shared,
				learned:    map[netip.AddrPort]time.Time{},
				pending:    map[[disco.TxIDLen]byte]pendingPing{},
				lastPingTo: map[netip.AddrPort]time.Time{},
			}
			c.peers[n.NodeKey] = p
		}
		p.name = n.Name
		eps := c.filterLocked(n.Endpoints)
		if !slices.Equal(eps, p.endpoints) {
			// 对端地址变了（例如换了网络）：有流量时立即重新探测。
			// 空闲前的直连地址照样保留（显示"上次直连"）：对端上报的地址列表经常变动（STUN 端口、IPv6 临时地址、
			// 偶尔取不到网卡地址），直连地址也可能本来就不在列表里（对端 Ping 过来时学到的）。
			// 恢复通信时先探测它，失效的话 pingTimeout 后照常退回中继，同时全量探测已经因为地址变化重新开始。
			p.endpoints = eps
			p.lastFullPing, p.discoInterval = time.Time{}, 0
		}
	}
	for k := range c.peers {
		if !seen[k] {
			delete(c.peers, k)
		}
	}
	for a, k := range c.byAddr {
		if !seen[k] {
			delete(c.byAddr, a)
		}
	}
}

func (c *Conn) filterLocked(in []netip.AddrPort) []netip.AddrPort {
	var out []netip.AddrPort
	for _, ap := range in {
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		if c.usableAddr(ap.Addr()) && ap.Port() != 0 && !slices.Contains(out, ap) {
			out = append(out, ap)
		}
	}
	return out
}

func (c *Conn) usableAddr(a netip.Addr) bool {
	// 不排除回环地址：网卡枚举本来就跳过回环网卡，显式绑定 127.0.0.1 时（测试）需要它
	if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() ||
		a.IsLinkLocalUnicast() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range c.opts.ExcludePrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// PeerStatus 返回到各在线对端的连接方式（上报给控制面，供管理后台展示）。
func (c *Conn) PeerStatus() []protocol.PeerStatus {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]protocol.PeerStatus, 0, len(c.peers))
	for _, p := range c.peers {
		ps := protocol.PeerStatus{NodeKey: p.key}
		if p.directLocked(now) {
			ps.Direct, ps.Addr = !p.degraded, p.best
			ps.LAN = c.isLANLocked(p.best.Addr())
			ps.LatencyMs = float64(p.bestLatency.Microseconds()) / 1000
			if lost, n := p.lossLocked(); n > 0 {
				ps.LossPct = float64(lost) * 100 / float64(n)
			}
			if p.copies > 1 && !p.degraded {
				ps.Copies = p.copies
			}
		} else if p.idleAddr.IsValid() {
			ps.Direct, ps.Idle, ps.Addr = true, true, p.idleAddr
			ps.LAN = c.isLANLocked(p.idleAddr.Addr())
		} else if now.Sub(p.lastSend) > activeTimeout && now.Sub(c.lastRelayRecv(p.key)) > activeTimeout {
			// 没有直连、也没有流量（还没通信过、换网或休眠唤醒后）：空闲，不算走中继
			ps.Idle = true
		}
		out = append(out, ps)
	}
	slices.SortFunc(out, func(a, b protocol.PeerStatus) int { return slices.Compare(a.NodeKey[:], b.NodeKey[:]) })
	return out
}

// noteRelayRecv 记录经中继收到对端数据的时间（只发不收的一端据此知道还有流量在走中继）。
func (c *Conn) noteRelayRecv(k key.Public) {
	now := time.Now().UnixNano()
	if v, ok := c.relayRecv.Load(k); ok {
		v.(*atomic.Int64).Store(now)
		return
	}
	t := new(atomic.Int64)
	t.Store(now)
	c.relayRecv.Store(k, t)
}

func (c *Conn) lastRelayRecv(k key.Public) time.Time {
	if v, ok := c.relayRecv.Load(k); ok {
		return time.Unix(0, v.(*atomic.Int64).Load())
	}
	return time.Time{}
}

// Path 返回到某个对端的当前路径（用于日志与状态显示）。
func (c *Conn) Path(k key.Public) (addr netip.AddrPort, latency time.Duration, direct bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.peers[k]; p != nil && p.useDirectLocked(time.Now()) {
		return p.best, p.bestLatency, true
	}
	return netip.AddrPort{}, 0, false
}

// ResetPaths 在网络变化（换网、休眠唤醒）后调用：旧的直连路径大概率已失效，
// 立即退回中继，有流量的对端会马上重新打洞。
func (c *Conn) ResetPaths() {
	c.mu.Lock()
	for _, p := range c.peers {
		p.best, p.bestUntil = netip.AddrPort{}, time.Time{}
		p.idleAddr, p.resumeAt = netip.AddrPort{}, time.Time{}
		p.lastFullPing, p.discoInterval = time.Time{}, 0
		clear(p.learned)
		clear(p.pending)
	}
	clear(c.byAddr)
	clear(c.observed)
	c.mu.Unlock()
	if c.pm != nil {
		c.pm.Invalidate() // 换网后旧映射无效，下次探测时重新申请
	}
	c.changed()
}

// PortMap 返回当前的端口映射（如 "UPnP 1.2.3.4:41700"），没有时为空。
func (c *Conn) PortMap() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pmDesc
}

// ---------- 定时任务：探测、心跳、超时 ----------

func (c *Conn) timerLoop() {
	t := time.NewTicker(tickInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			c.tick(now)
		}
	}
}

type pingJob struct {
	p     *peer
	addrs []netip.AddrPort
	cmm   bool
}

func (c *Conn) tick(now time.Time) {
	if c.pconn == nil {
		return
	}
	var jobs []pingJob
	var lost []string
	var qual []string
	idled := false
	c.mu.Lock()
	for _, p := range c.peers {
		for tx, pp := range p.pending {
			if !pp.missed && now.Sub(pp.sent) > probeLossTimeout {
				pp.missed = true
				p.pending[tx] = pp
				if pp.addr == p.best && p.recordProbeLocked(pp.addr, false) {
					qual = append(qual, c.qualityMsgLocked(p))
				}
			}
			if now.Sub(pp.sent) > pingTimeout {
				delete(p.pending, tx)
			}
		}
		for a, t := range p.learned {
			if now.Sub(t) > learnedTTL {
				delete(p.learned, a)
			}
		}
		if p.best.IsValid() && !now.Before(p.bestUntil) {
			if now.Sub(p.lastSend) > activeTimeout {
				// 没有流量、心跳已停：只是空闲，不是断开
				p.idleAddr, p.resumeAt = p.best, time.Time{}
				idled = true
			} else {
				lost = append(lost, p.name)
				p.idleAddr, p.resumeAt = netip.AddrPort{}, time.Time{}
			}
			p.best, p.bestLatency = netip.AddrPort{}, 0
			p.lastFullPing, p.discoInterval = time.Time{}, 0
		}
		// 空闲后恢复通信，过了探测超时仍没打通：确实改走中继了
		if p.idleAddr.IsValid() && !p.resumeAt.IsZero() && now.Sub(p.resumeAt) > pingTimeout {
			lost = append(lost, p.name)
			p.idleAddr, p.resumeAt = netip.AddrPort{}, time.Time{}
		}
		if now.Sub(p.lastSend) > activeTimeout {
			continue
		}
		if p.directLocked(now) {
			// 超过一半信任时间没收到 Pong（丢包较多的线路）：改为每 0.5 秒探测一次，
			// 避免偶发丢包被误判为直连中断
			urgent := p.bestUntil.Sub(now) < trustDuration/2 && now.Sub(p.lastHeartbeat) >= minPingGap
			// 最近有丢包或已暂走中继时每秒探测一次，尽快得出准确的丢包率
			interval := heartbeatInterval
			if lost, _ := p.lossLocked(); p.degraded || lost > 0 {
				interval = time.Second
			}
			if urgent || now.Sub(p.lastHeartbeat) >= interval {
				p.lastHeartbeat = now
				jobs = append(jobs, pingJob{p: p, addrs: []netip.AddrPort{p.best}})
			}
			if now.Sub(p.lastFullPing) >= upgradeInterval {
				p.lastFullPing = now
				others := slices.DeleteFunc(c.candidatesLocked(p), func(a netip.AddrPort) bool { return a == p.best })
				jobs = append(jobs, pingJob{p: p, addrs: others})
			}
		} else if now.Sub(p.lastFullPing) >= p.discoInterval {
			p.lastFullPing = now
			p.discoInterval = min(max(p.discoInterval*2, time.Second), maxDiscoInterval)
			jobs = append(jobs, pingJob{p: p, addrs: c.candidatesLocked(p), cmm: true})
		}
	}
	for a, t := range c.observed {
		if now.Sub(t) > observedTTL {
			delete(c.observed, a)
		}
	}
	myEPs := c.endpointsLocked()
	c.mu.Unlock()

	for _, name := range lost {
		c.opts.Logf("P2P 直连已断开：%s，改走中继", name)
	}
	for _, m := range qual {
		c.opts.Logf("%s", m)
	}
	if len(lost) > 0 || len(qual) > 0 || idled {
		c.changed()
	}
	for _, j := range jobs {
		for _, a := range j.addrs {
			c.sendPing(j.p, a)
		}
		if j.cmm && len(myEPs) > 0 {
			// 经中继告诉对方"请也向我发 Ping"：双方同时向外发包，NAT 才会放行彼此的包
			c.sendRelayDisco(j.p, &disco.Message{Type: disco.TypeCallMeMaybe, Endpoints: myEPs})
		}
	}
}

func (c *Conn) candidatesLocked(p *peer) []netip.AddrPort {
	var out []netip.AddrPort
	add := func(a netip.AddrPort) {
		if len(out) < maxCandidates && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	for a := range p.learned {
		add(a)
	}
	for _, a := range p.endpoints {
		add(a)
	}
	for _, a := range p.cmm {
		add(a)
	}
	return out
}

// ---------- disco 收发 ----------

func (c *Conn) sendPing(p *peer, addr netip.AddrPort) {
	now := time.Now()
	tx := disco.NewTxID()
	c.mu.Lock()
	// 留 10% 余量：定时器每 500ms 触发一次，取时间的先后差几微秒不应导致跳过
	if now.Sub(p.lastPingTo[addr]) < minPingGap*9/10 {
		c.mu.Unlock()
		return
	}
	p.lastPingTo[addr] = now
	p.pending[tx] = pendingPing{addr: addr, sent: now}
	c.mu.Unlock()
	c.writeUDP(disco.Seal(&p.shared, c.self, &disco.Message{Type: disco.TypePing, TxID: tx}), addr)
}

func (c *Conn) sendRelayDisco(p *peer, m *disco.Message) {
	c.rc.Send(p.key, disco.Seal(&p.shared, c.self, m))
}

func (c *Conn) writeUDP(b []byte, addr netip.AddrPort) error {
	if c.pconn == nil {
		return net.ErrClosed
	}
	if c.dropUDP() {
		return nil // 模拟丢包：包"发出去"了但永远到不了
	}
	_, err := c.pconn.WriteToUDPAddrPort(b, addr)
	return err
}

// handleDisco 处理一条 disco 消息。viaRelay 为 true 时 relaySrc 是中继声明的来源（已由服务器认证）。
func (c *Conn) handleDisco(b []byte, src netip.AddrPort, viaRelay bool, relaySrc key.Public) {
	sender, ok := disco.Sender(b)
	if !ok || (viaRelay && sender != relaySrc) {
		return
	}
	c.mu.Lock()
	p := c.peers[sender]
	c.mu.Unlock()
	if p == nil {
		return
	}
	m, err := disco.Open(&p.shared, b)
	if err != nil {
		return
	}
	now := time.Now()
	switch m.Type {
	case disco.TypePing:
		if viaRelay {
			return
		}
		c.mu.Lock()
		c.byAddr[src] = sender
		p.learned[src] = now
		pingBack := !p.directLocked(now)
		c.mu.Unlock()
		c.writeUDP(disco.Seal(&p.shared, c.self, &disco.Message{Type: disco.TypePong, TxID: m.TxID, Src: src}), src)
		if pingBack {
			// 对方能打到我们，我们也立即回打一个 Ping，让本端尽快确认这条路径
			c.sendPing(p, src)
		}

	case disco.TypePong:
		if viaRelay {
			return
		}
		c.mu.Lock()
		pp, ok := p.pending[m.TxID]
		if !ok {
			c.mu.Unlock()
			return
		}
		delete(p.pending, m.TxID)
		lat := now.Sub(pp.sent)
		c.byAddr[pp.addr] = sender
		c.byAddr[src] = sender
		was, wasDirect := p.best, p.directLocked(now)
		wasIdle := p.idleAddr.IsValid()
		if !wasDirect || pp.addr == p.best ||
			betterPath(c.isLANLocked(pp.addr.Addr()), lat, c.isLANLocked(p.best.Addr()), p.bestLatency) {
			p.best, p.bestLatency = pp.addr, lat
			p.idleAddr, p.resumeAt = netip.AddrPort{}, time.Time{}
		}
		qualMsg := ""
		if pp.addr == p.best {
			p.bestUntil = now.Add(trustDuration)
			if !pp.missed && p.recordProbeLocked(pp.addr, true) {
				qualMsg = c.qualityMsgLocked(p)
			}
		}
		// 对方看到的来源地址就是本机在对方眼中的地址（STUN 不可用时也能得知公网地址）
		newObserved := false
		if m.Src.IsValid() && c.nat != "hard" && c.usableAddr(m.Src.Addr()) &&
			!slices.Contains(c.localEPs, m.Src) && !slices.Contains(c.stunEPs, m.Src) {
			if _, ok := c.observed[m.Src]; ok {
				c.observed[m.Src] = now
			} else if len(c.observed) < 4 {
				c.observed[m.Src] = now
				newObserved = true
			}
		}
		best, name := p.best, p.name
		c.mu.Unlock()
		if qualMsg != "" {
			c.opts.Logf("%s", qualMsg)
			c.changed()
		}
		switch {
		case !wasDirect && wasIdle:
			c.opts.Logf("P2P 直连已恢复：%s 经 %v（延迟 %v）", name, best, lat.Round(100*time.Microsecond))
		case !wasDirect:
			c.opts.Logf("P2P 直连已建立：%s 经 %v（延迟 %v）", name, best, lat.Round(100*time.Microsecond))
		case best != was:
			c.opts.Logf("P2P 直连路径切换：%s 改经 %v（延迟 %v）", name, best, lat.Round(100*time.Microsecond))
		}
		if !wasDirect || best != was || newObserved {
			c.changed()
		}

	case disco.TypeCallMeMaybe:
		c.mu.Lock()
		p.cmm = c.filterLocked(m.Endpoints)
		addrs := slices.Clone(p.cmm)
		direct := p.directLocked(now)
		c.mu.Unlock()
		if !direct {
			for _, a := range addrs {
				c.sendPing(p, a)
			}
		}
	}
}

// ---------- UDP 接收 ----------

func (c *Conn) readLoop() {
	buf := make([]byte, 64<<10)
	errs := 0
	for {
		n, src, err := c.pconn.ReadFromUDPAddrPort(buf)
		if err != nil {
			select {
			case <-c.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Windows 上收到 ICMP 端口不可达后，下一次读取会返回错误，忽略即可
			if errs++; errs > 100 {
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		errs = 0
		if c.dropUDP() {
			continue
		}
		c.handleUDP(buf[:n], netip.AddrPortFrom(src.Addr().Unmap(), src.Port()))
	}
}

// handleUDP 处理一个从公网收到的包。任何人都能往这个端口发包，
// 所以解析器里的 bug 只丢掉这一个包，不能让整个进程崩溃。
func (c *Conn) handleUDP(b []byte, src netip.AddrPort) {
	defer func() {
		if r := recover(); r != nil {
			c.opts.Logf("magicsock: 丢弃来自 %v 的异常包（%d 字节）：%v", src, len(b), r)
		}
	}()
	switch {
	case disco.Is(b):
		c.handleDisco(b, src, false, key.Public{})
	case stun.IsResponse(b):
		c.handleSTUN(b)
	default:
		c.mu.Lock()
		k, ok := c.byAddr[src]
		c.mu.Unlock()
		if !ok {
			return // 来源未经验证，丢弃
		}
		select {
		case c.udpRecv <- relay.Packet{Src: k, Data: append([]byte(nil), b...)}:
		default:
		}
	}
}

func (c *Conn) qualityMsgLocked(p *peer) string {
	lost, n := p.lossLocked()
	switch {
	case p.degraded:
		return fmt.Sprintf("P2P 直连丢包严重：%s 经 %v 最近 %d 次探测丢失 %d 次，数据暂时改走中继", p.name, p.qualAddr, n, lost)
	case p.copies > 1:
		return fmt.Sprintf("P2P 直连有丢包：%s 最近 %d 次探测丢失 %d 次，每个包改为发 %d 份", p.name, n, lost, p.copies)
	}
	return fmt.Sprintf("P2P 直连质量良好：%s 经 %v，每个包发 1 份", p.name, p.qualAddr)
}

// ---------- 本机候选地址 ----------

// Endpoints 返回本机当前的候选地址（上报给控制面）。
func (c *Conn) Endpoints() []netip.AddrPort {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.endpointsLocked()
}

// NAT 返回 NAT 类型探测结果（只看 IPv4）。
func (c *Conn) NAT() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nat
}

// IPv6 返回本机 IPv6 是否能连通公网（经 IPv6 向 STUN 服务器询问成功）。
// 两端都有可用的 IPv6 时，通常不需要打洞就能直连。
func (c *Conn) IPv6() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ipv6
}

func (c *Conn) endpointsLocked() []netip.AddrPort {
	var out []netip.AddrPort
	add := func(a netip.AddrPort) {
		if len(out) < maxEndpoints && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	// 公网地址放前面（服务端最多保存 16 个）；端口映射地址最可靠，放最前
	if c.pmEP.IsValid() {
		add(c.pmEP)
	}
	for _, a := range c.stunEPs {
		add(a)
	}
	for a := range c.observed {
		add(a)
	}
	for _, a := range c.localEPs {
		add(a)
	}
	return out
}

// UpdateEndpoints 重新收集本机候选地址（网卡地址 + STUN），返回是否有变化。
func (c *Conn) UpdateEndpoints(ctx context.Context) bool {
	if c.pconn == nil {
		return false
	}
	resolver := net.DefaultResolver
	if c.opts.ListenAddr == "" {
		resolver = c.applyBypass()
	}
	local, lan := c.localAddrs()
	// 端口映射与 STUN 并行进行（路由器不支持时可能要等一两秒）
	var pmEP netip.AddrPort
	var pmDesc string
	pmDone := make(chan struct{})
	go func() {
		defer close(pmDone)
		if c.pm == nil {
			return
		}
		mctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if m := c.pm.Map(mctx, c.port); m != nil {
			pmEP, pmDesc = m.External, m.String()
		}
	}()
	var mapped4, mapped6 []netip.AddrPort
	c.mu.Lock()
	servers := slices.Concat(c.extraSTUN, c.opts.STUNServers)
	c.mu.Unlock()
	if !c.opts.DisableSTUN && len(servers) > 0 {
		mapped4, mapped6 = c.stunProbe(ctx, resolver, servers)
	}
	<-pmDone
	nat := classifyNAT(mapped4, local)
	var uniq []netip.AddrPort
	ipv6 := false
	for _, a := range slices.Concat(mapped4, mapped6) {
		if !c.usableAddr(a.Addr()) {
			continue
		}
		ipv6 = ipv6 || a.Addr().Is6()
		if !slices.Contains(uniq, a) {
			uniq = append(uniq, a)
		}
	}
	c.mu.Lock()
	changed := !slices.Equal(local, c.localEPs) || !slices.Equal(uniq, c.stunEPs) || nat != c.nat || pmEP != c.pmEP || ipv6 != c.ipv6
	c.localEPs, c.stunEPs, c.nat, c.ipv6 = local, uniq, nat, ipv6
	c.lanPrefixes = lan
	c.pmEP, c.pmDesc = pmEP, pmDesc
	if nat == "hard" {
		clear(c.observed)
	}
	c.mu.Unlock()
	if changed {
		c.changed()
	}
	return changed
}

// LocalFingerprint 返回本机网卡地址的指纹，用于检测网络变化。
func (c *Conn) LocalFingerprint() string {
	eps, _ := c.localAddrs()
	return fmt.Sprint(eps)
}

// localAddrs 返回本机候选地址，以及这些网卡所在的网段（用于判断对端是否在同一局域网）。
func (c *Conn) localAddrs() (eps []netip.AddrPort, lan []netip.Prefix) {
	if c.pconn == nil {
		return nil, nil
	}
	la := c.pconn.LocalAddr().(*net.UDPAddr).AddrPort()
	if a := la.Addr().Unmap(); !a.IsUnspecified() {
		return []netip.AddrPort{netip.AddrPortFrom(a, c.port)}, nil
	}
	addrs, err := c.interfaceAddrs()
	if err != nil {
		return nil, nil
	}
	var v4, v6 []netip.AddrPort
	for _, a := range addrs {
		ip := a.Addr().Unmap()
		if !c.usableAddr(ip) {
			continue
		}
		if ones := a.Bits(); ones > 0 && ones < ip.BitLen() {
			if pfx, err := ip.Prefix(ones); err == nil && !slices.Contains(lan, pfx) {
				lan = append(lan, pfx)
			}
		}
		ap := netip.AddrPortFrom(ip, c.port)
		if ip.Is4() {
			v4 = append(v4, ap)
		} else if ip.IsGlobalUnicast() && !ip.IsPrivate() && len(v6) < maxLocalV6 {
			// IPv6 只取全局地址：很多网络 IPv6 无需打洞即可直连。
			// 稳定地址和临时（隐私）地址都要：系统向外发包时通常用临时地址作源地址，
			// 对方的防火墙只放行来自这个地址的回包，双方都得知道它才能打通。
			v6 = append(v6, ap)
		}
	}
	slices.SortFunc(v4, func(a, b netip.AddrPort) int { return a.Compare(b) })
	slices.SortFunc(v6, func(a, b netip.AddrPort) int { return a.Compare(b) })
	return append(v4, v6...), lan
}

// interfaceAddrs 返回本机网卡地址：宿主提供了 LocalAddrs 时用它，否则枚举系统网卡（跳过虚拟网卡）。
func (c *Conn) interfaceAddrs() ([]netip.Prefix, error) {
	if c.opts.LocalAddrs != nil {
		return c.opts.LocalAddrs()
	}
	return InterfaceAddrs(skipInterface)
}

// InterfaceAddrs 枚举系统中已启用的非回环网卡的地址（带网段长度，未掩码），skip 返回 true 的网卡跳过。
func InterfaceAddrs(skip func(name string) bool) ([]netip.Prefix, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || (skip != nil && skip(ifc.Name)) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ones, bits := ipn.Mask.Size()
			if ip.Is4In6() && bits == 128 {
				ones -= 96
			}
			ip = ip.Unmap()
			if ones < 0 || ones > ip.BitLen() {
				ones = ip.BitLen()
			}
			out = append(out, netip.PrefixFrom(ip, ones))
		}
	}
	return out, nil
}

// isLANLocked 判断对端地址是否在本机所在的局域网内：私有地址（192.168.x.x、10.x.x.x、fd00::/8 等），
// 或与本机某块网卡同网段（例如同一路由器下的 IPv6 公网地址，前缀相同）。
func (c *Conn) isLANLocked(a netip.Addr) bool {
	a = a.Unmap()
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return true
	}
	for _, p := range c.lanPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// betterPath 判断新测到的路径（addr，延迟 lat）是否应替换当前路径（cur，延迟 curLat）。
// 局域网路径优先：延迟相近时选局域网；同类路径之间要明显更快才切换，避免来回抖动。
func betterPath(lanNew bool, lat time.Duration, lanCur bool, curLat time.Duration) bool {
	switch {
	case lanNew == lanCur:
		// 同类路径：快 20% 且至少 1ms
		return lat < curLat*4/5 && curLat-lat > time.Millisecond
	case lanNew:
		// 换到局域网：不比当前慢太多即可（单次测量有抖动，手机 Wi-Fi 省电时尤其明显）
		return lat <= curLat*3/2+2*time.Millisecond
	default:
		// 离开局域网：公网路径必须快很多（门槛比换到局域网高，避免在两者之间反复切换）
		return curLat > lat*2+5*time.Millisecond
	}
}

// skipInterface 排除虚拟网卡（容器网桥、其他 VPN 等），减少无用的探测。
// skipInterface 判断是否为虚拟网卡（容器、虚拟机、VPN、代理软件的 TUN），这些网卡上的地址不作为候选地址。
// Windows 上的网卡名是"友好名称"，代理软件通常用自己的名字命名（Clash、Meta、sing-box 等）。
func skipInterface(name string) bool {
	n := strings.ToLower(name)
	// Hyper-V 外部虚拟交换机（vEthernet (外部网络) 等）承载的是物理网卡流量；只跳过内部的 Default Switch 与 WSL
	if strings.HasPrefix(n, "vethernet") {
		return strings.Contains(n, "default switch") || strings.Contains(n, "wsl")
	}
	for _, p := range []string{"docker", "veth", "br-", "virbr", "vmnet", "vboxnet", "utun", "tun", "tap", "wg", "tailscale", "zt", "meshnet",
		"clash", "meta", "mihomo", "sing", "wintun", "wireguard", "openvpn", "v2ray", "xray", "nekoray", "hiddify", "vmware", "virtualbox", "zerotier", "radmin", "hamachi"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// fakeIPRange 是代理软件 TUN 模式常用的地址段（RFC 2544 基准测试地址，公网不会使用）。
var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")

func classifyNAT(mapped, local []netip.AddrPort) string {
	if len(mapped) == 0 {
		return ""
	}
	for _, m := range mapped {
		if slices.Contains(local, m) {
			return "none" // 本机直接拥有公网地址
		}
	}
	if len(mapped) < 2 {
		return ""
	}
	for _, m := range mapped[1:] {
		if m != mapped[0] {
			return "hard" // 访问不同目标时映射出的端口不同：对称型 NAT，打洞困难
		}
	}
	return "easy"
}

// handleRelayDisco 处理经中继收到的打洞消息，同样不让解析异常拖垮进程。
func (c *Conn) handleRelayDisco(p relay.Packet) {
	defer func() {
		if r := recover(); r != nil {
			c.opts.Logf("magicsock: 丢弃经中继收到的异常打洞消息（%d 字节）：%v", len(p.Data), r)
		}
	}()
	c.handleDisco(p.Data, netip.AddrPort{}, true, p.Src)
}

// ---------- STUN ----------

func (c *Conn) handleSTUN(b []byte) {
	tx, addr, err := stun.ParseResponse(b)
	if err != nil {
		return
	}
	c.mu.Lock()
	ch := c.stunPending[tx]
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- addr:
		default:
		}
	}
}

// SetExtraSTUN 设置额外的 STUN 服务器（中继节点提供的），与内置列表一起使用。
// 返回 true 表示列表有变化（调用方可以重新探测公网地址）。
func (c *Conn) SetExtraSTUN(servers []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Equal(c.extraSTUN, servers) {
		return false
	}
	c.extraSTUN = slices.Clone(servers)
	return true
}

// stunProbe 并发地分别经 IPv4、IPv6 询问多个 STUN 服务器，返回各自看到的映射地址。
func (c *Conn) stunProbe(ctx context.Context, resolver *net.Resolver, servers []string) (v4, v6 []netip.AddrPort) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range servers {
		for _, network := range []string{"ip4", "ip6"} {
			wg.Go(func() {
				a, ok := c.stunOne(ctx, resolver, s, network)
				if !ok {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if a.Addr().Is4() {
					v4 = append(v4, a)
				} else {
					v6 = append(v6, a)
				}
			})
		}
	}
	wg.Wait()
	return v4, v6
}

func (c *Conn) stunOne(ctx context.Context, resolver *net.Resolver, server, network string) (netip.AddrPort, bool) {
	host, portStr, err := net.SplitHostPort(server)
	if err != nil {
		return netip.AddrPort{}, false
	}
	port, err := net.LookupPort("udp", portStr)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var dstIP netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		// 直接写 IP 的服务器只按它本身的协议询问一次
		if ip = ip.Unmap(); ip.Is4() != (network == "ip4") {
			return netip.AddrPort{}, false
		}
		dstIP = ip
	} else {
		ips, err := resolver.LookupNetIP(ctx, network, host)
		if err != nil || len(ips) == 0 {
			return netip.AddrPort{}, false
		}
		dstIP = ips[0].Unmap()
		if dstIP.Is4() != (network == "ip4") {
			return netip.AddrPort{}, false
		}
	}
	dst := netip.AddrPortFrom(dstIP, uint16(port))
	if !c.usableAddr(dst.Addr()) {
		return netip.AddrPort{}, false // 解析到 fake-ip（本机开了代理），结果没有意义
	}
	tx, req := stun.Request()
	ch := make(chan netip.AddrPort, 1)
	c.mu.Lock()
	c.stunPending[tx] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.stunPending, tx)
		c.mu.Unlock()
	}()
	retry := time.NewTicker(700 * time.Millisecond)
	defer retry.Stop()
	c.writeUDP(req, dst)
	for {
		select {
		case a := <-ch:
			return a, true
		case <-retry.C:
			c.writeUDP(req, dst)
		case <-ctx.Done():
			return netip.AddrPort{}, false
		case <-c.done:
			return netip.AddrPort{}, false
		}
	}
}

// ---------- wireguard-go 接口 ----------

// Bind 返回给 wireguard-go 使用的 conn.Bind。
func (c *Conn) Bind() conn.Bind { return (*bind)(c) }

type bind Conn

var _ conn.Bind = (*bind)(nil)

func (b *bind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	c := (*Conn)(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bindClosed != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	closed := make(chan struct{})
	c.bindClosed = closed
	recvRelay := func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		for {
			select {
			case p := <-c.rc.Recv():
				if disco.Is(p.Data) {
					c.handleRelayDisco(p)
					continue
				}
				c.noteRelayRecv(p.Src)
				sizes[0] = copy(packets[0], p.Data)
				eps[0] = &Endpoint{Key: p.Src}
				return 1, nil
			case <-closed:
				return 0, net.ErrClosed
			}
		}
	}
	fns := []conn.ReceiveFunc{recvRelay}
	if c.pconn != nil {
		fns = append(fns, func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
			select {
			case p := <-c.udpRecv:
				sizes[0] = copy(packets[0], p.Data)
				eps[0] = &Endpoint{Key: p.Src}
				return 1, nil
			case <-closed:
				return 0, net.ErrClosed
			}
		})
	}
	return fns, c.port, nil
}

func (b *bind) Close() error {
	c := (*Conn)(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bindClosed != nil {
		close(c.bindClosed)
		c.bindClosed = nil
	}
	return nil
}

func (b *bind) SetMark(uint32) error { return nil }

func (b *bind) BatchSize() int { return 1 }

func (b *bind) Send(bufs [][]byte, ep conn.Endpoint) error {
	c := (*Conn)(b)
	e, ok := ep.(*Endpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	now := time.Now()
	var addr, resume netip.AddrPort
	var rp *peer
	copies := 1
	c.mu.Lock()
	if p := c.peers[e.Key]; p != nil {
		p.lastSend = now
		if p.useDirectLocked(now) {
			addr = p.best
			copies = max(p.copies, 1)
		} else if p.idleAddr.IsValid() && p.resumeAt.IsZero() {
			// 空闲后第一次发包：立即探测上次的直连地址，不等下一轮定时探测
			p.resumeAt, resume, rp = now, p.idleAddr, p
		}
	}
	c.mu.Unlock()
	if rp != nil {
		c.sendPing(rp, resume)
	}

	var errs []error
	for _, buf := range bufs {
		if addr.IsValid() {
			err := c.writeUDP(buf, addr)
			for i := 1; i < copies && err == nil; i++ {
				err = c.writeUDP(buf, addr)
			}
			if err == nil {
				continue
			}
			// UDP 发送失败（例如网络不可达）：本包及后续包改走中继
			addr = netip.AddrPort{}
		}
		if err := c.rc.Send(e.Key, buf); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ParseEndpoint 解析 UAPI 中 "endpoint=<公钥十六进制>"。
func (b *bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	k, err := key.ParsePublicHex(s)
	if err != nil {
		return nil, err
	}
	return &Endpoint{Key: k}, nil
}

// Endpoint 用对端公钥标识"地址"；实际走直连还是中继由 Conn 动态决定。
type Endpoint struct{ Key key.Public }

func (e *Endpoint) ClearSrc()           {}
func (e *Endpoint) SrcToString() string { return "" }
func (e *Endpoint) DstToString() string { return e.Key.Hex() }
func (e *Endpoint) DstToBytes() []byte  { return e.Key[:] }
func (e *Endpoint) DstIP() netip.Addr   { return netip.Addr{} }
func (e *Endpoint) SrcIP() netip.Addr   { return netip.Addr{} }
