package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
	"github.com/5ibug/meshnet/internal/update"
)

// 本地接口：客户端运行时在本机提供只读的状态查询，供 meshnet status、以后的 TUI / GUI 使用。
//
//	macOS / Linux：Unix 套接字 /var/run/meshnet.sock
//	Windows：      http://127.0.0.1:41641
//
// 只提供只读信息（设备列表、连接方式、流量），不含密钥和令牌，所以允许本机普通用户访问。

// DefaultLocalAPI 返回本地接口的默认地址：以 / 开头的是 Unix 套接字路径，否则是 TCP 地址。
func DefaultLocalAPI() string {
	if runtime.GOOS == "windows" {
		return "127.0.0.1:41641"
	}
	return "/var/run/meshnet.sock"
}

// Status 是客户端当前的运行状态。
type Status struct {
	// State 是客户端状态：needs_login（未登录）、logging_in（等待浏览器批准）、
	// stopped（已断开）、starting（连接中）、running（已连接）
	State string `json:"state"`
	// Error 是最近一次连接失败的原因（连接成功后清空）
	Error string `json:"error,omitempty"`
	// AuthURL / AuthCode 在 logging_in 时给出：在浏览器中打开 AuthURL 批准本设备
	AuthURL  string `json:"auth_url,omitempty"`
	AuthCode string `json:"auth_code,omitempty"`

	Version        string        `json:"version"`
	Server         string        `json:"server"`
	User           string        `json:"user"`
	Self           protocol.Node `json:"self"`
	Prefix         netip.Prefix  `json:"prefix"`
	RelayConnected bool          `json:"relay_connected"`
	// Relays 是各中继区域的延迟与连接状态（服务端只有一个中继时为空）。
	Relays     []relay.RegionStatus `json:"relays,omitempty"`
	NAT        string               `json:"nat,omitempty"`
	IPv6       bool                 `json:"ipv6,omitempty"` // 本机 IPv6 能连通公网
	PortMap    string               `json:"portmap,omitempty"`
	DNSName    string               `json:"dns_name,omitempty"`  // 本机的 MagicDNS 域名
	MagicDNS   string               `json:"magic_dns,omitempty"` // MagicDNS 服务器地址
	Endpoints  []string             `json:"endpoints"`
	ListenPort int                  `json:"listen_port,omitempty"`
	Started    time.Time            `json:"started"`
	Peers      []PeerInfo           `json:"peers"`
	// Update 是服务端发布的、比本机更新的版本（没有时为空）。
	Update *update.Info `json:"update,omitempty"`
	// 子网路由：本机申请转发的网段（已批准的在 Self.Routes 中）、是否使用其他设备转发的网段
	AdvertiseRoutes []netip.Prefix `json:"advertise_routes"`
	AcceptRoutes    bool           `json:"accept_routes"`
	// 自动安装更新：是否开启、本进程能否安装（系统服务）、正在安装的版本、上次安装失败的原因
	AutoUpdate   bool   `json:"auto_update"`
	CanInstall   bool   `json:"can_install"`
	Installing   string `json:"installing,omitempty"`
	InstallError string `json:"install_error,omitempty"`
	// ApplyError：网络配置没有完全生效的原因（客户端会自动重试）；MagicDNSError：系统没有把 .mesh 域名交给 MagicDNS 的原因
	ApplyError    string `json:"apply_error,omitempty"`
	MagicDNSError string `json:"magic_dns_error,omitempty"`
	// LastSync：最近一次与服务器同步成功的时间；SyncError：之后同步失败的原因（客户端会自动重试）
	LastSync  time.Time `json:"last_sync,omitempty"`
	SyncError string    `json:"sync_error,omitempty"`
	// 消息中心：未读公告数、还没有弹出过的强制公告（界面弹出后调用 MarkRead）
	Unread int                `json:"unread,omitempty"`
	Popups []protocol.Message `json:"popups,omitempty"`
	// FeedbackURL 是问题反馈地址
	FeedbackURL string `json:"feedback_url"`
}

// RouteInfo 是对端转发的一个网段，以及本机是否在使用它。
type RouteInfo struct {
	Prefix netip.Prefix `json:"prefix"`
	Active bool         `json:"active"`
	Note   string       `json:"note,omitempty"` // 没有使用的原因
}

// PeerInfo 是一台对端设备的信息与连接状态。
type PeerInfo struct {
	Name     string     `json:"name"`
	IP       netip.Addr `json:"ip"`
	DNSName  string     `json:"dns_name,omitempty"`
	OS       string     `json:"os"`
	Online   bool       `json:"online"`
	LastSeen time.Time  `json:"last_seen,omitempty"`
	// Path：direct（点对点直连）、relay（经服务器中继）、offline
	Path      string  `json:"path"`
	Addr      string  `json:"addr,omitempty"` // 直连地址
	LatencyMs float64 `json:"latency_ms,omitempty"`
	LossPct   float64 `json:"loss_pct,omitempty"`
	Copies    int     `json:"copies,omitempty"`
	LAN       bool    `json:"lan,omitempty"`  // 直连地址在局域网内
	Idle      bool    `json:"idle,omitempty"` // 空闲：没有流量。Path 为 direct 时是空闲前的直连路径；为 relay 时表示还没直连过（不是真的在走中继）
	// WireGuard 统计
	RxBytes       uint64    `json:"rx_bytes"`
	TxBytes       uint64    `json:"tx_bytes"`
	LastHandshake time.Time `json:"last_handshake,omitempty"`
	// Routes 是该设备转发的局域网网段（子网路由）
	Routes []RouteInfo `json:"routes,omitempty"`
}

// statusSource 由运行中的引擎提供，用来生成 Status。
type statusSource struct {
	mu      sync.Mutex
	st      *State
	nm      *protocol.NetMap
	version string
	started time.Time
	// applyErr 是网络配置没有完全生效的原因（如系统路由添加失败），dnsErr 是系统 DNS 没有配置成功的原因
	applyErr string
	dnsErr   string
	// lastSync 是最近一次成功向服务器取到网络地图（含长轮询无变化）的时间，syncErr 是之后同步失败的原因
	lastSync time.Time
	syncErr  string
}

func (e *engine) setSync(err error) {
	e.status.mu.Lock()
	defer e.status.mu.Unlock()
	if err != nil {
		e.status.syncErr = err.Error()
		return
	}
	e.status.syncErr, e.status.lastSync = "", time.Now()
}

func (e *engine) setNetMap(nm *protocol.NetMap) {
	e.status.mu.Lock()
	e.status.nm = nm
	e.status.mu.Unlock()
}

// Status 汇总网络地图、P2P 连接层和 WireGuard 的状态。
func (e *engine) Status() *Status {
	e.status.mu.Lock()
	nm, st := e.status.nm, e.status.st
	out := &Status{Version: e.status.version, Started: e.status.started, ApplyError: e.status.applyErr, MagicDNSError: e.status.dnsErr,
		LastSync: e.status.lastSync, SyncError: e.status.syncErr}
	e.status.mu.Unlock()

	out.Server, out.User = st.Server, st.User
	out.AdvertiseRoutes, out.AcceptRoutes = e.advertised(), e.acceptingRoutes()
	if out.AdvertiseRoutes == nil {
		out.AdvertiseRoutes = []netip.Prefix{}
	}
	e.applyMu.Lock()
	active := map[key.Public][]netip.Prefix{}
	for k, pc := range e.peers {
		active[k] = pc.routes
	}
	notes := e.routeNotes
	e.applyMu.Unlock()
	out.RelayConnected = e.rc.Connected()
	out.Relays = e.rc.Status()
	out.NAT = e.ms.NAT()
	out.IPv6 = e.ms.IPv6()
	out.PortMap = e.ms.PortMap()
	out.ListenPort = int(e.ms.Port())
	out.Endpoints = []string{}
	for _, ep := range e.ms.Endpoints() {
		out.Endpoints = append(out.Endpoints, ep.String())
	}
	out.Peers = []PeerInfo{}
	e.fillMessages(out)
	if nm == nil {
		return out
	}
	out.Self, out.Prefix = nm.Self, nm.Prefix
	out.DNSName, out.MagicDNS = FQDN(nm.Self.Name), e.dns.ip.String()

	paths := map[key.Public]protocol.PeerStatus{}
	for _, ps := range e.ms.PeerStatus() {
		paths[ps.NodeKey] = ps
	}
	wgStats := e.wgStats()
	for _, p := range nm.Peers {
		pi := PeerInfo{Name: p.Name, DNSName: FQDN(p.Name), IP: p.IP, OS: p.OS, Online: p.Online, LastSeen: p.LastSeen, Path: "offline"}
		if p.Online {
			pi.Path = "relay"
			if ps, ok := paths[p.NodeKey]; ok {
				if ps.Direct {
					pi.Path = "direct"
				}
				if ps.Addr.IsValid() {
					pi.Addr = ps.Addr.String()
				}
				pi.LatencyMs, pi.LossPct, pi.Copies, pi.LAN, pi.Idle = ps.LatencyMs, ps.LossPct, ps.Copies, ps.LAN, ps.Idle
			}
		}
		if ws, ok := wgStats[p.NodeKey.Hex()]; ok {
			pi.RxBytes, pi.TxBytes, pi.LastHandshake = ws.rx, ws.tx, ws.handshake
		}
		for _, r := range p.Routes {
			ri := RouteInfo{Prefix: r, Active: slices.Contains(active[p.NodeKey], r)}
			if !ri.Active {
				ri.Note = notes[r]
			}
			pi.Routes = append(pi.Routes, ri)
		}
		out.Peers = append(out.Peers, pi)
	}
	sort.Slice(out.Peers, func(i, j int) bool { return out.Peers[i].IP.Less(out.Peers[j].IP) })
	return out
}

type wgPeerStats struct {
	rx, tx    uint64
	handshake time.Time
}

// wgStats 从 WireGuard 的 UAPI 输出中解析每个对端的流量与最近握手时间（键为十六进制公钥）。
func (e *engine) wgStats() map[string]wgPeerStats {
	out := map[string]wgPeerStats{}
	s, err := e.wg.IpcGet()
	if err != nil {
		return out
	}
	var cur string
	var ws wgPeerStats
	var sec int64
	flush := func() {
		if cur != "" {
			if sec > 0 {
				ws.handshake = time.Unix(sec, 0)
			}
			out[cur] = ws
		}
	}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		switch k {
		case "public_key":
			flush()
			cur, ws, sec = v, wgPeerStats{}, 0
		case "rx_bytes":
			ws.rx, _ = strconv.ParseUint(v, 10, 64)
		case "tx_bytes":
			ws.tx, _ = strconv.ParseUint(v, 10, 64)
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	flush()
	return out
}

// LocalClient 是本地接口的客户端（命令行、TUI、GUI 使用）。
type LocalClient struct {
	Addr string // 为空时使用 DefaultLocalAPI()
}

// ErrNotRunning 表示本机没有正在运行的客户端。
var ErrNotRunning = errors.New("客户端未运行")

func (c *LocalClient) do(ctx context.Context, method, path string, body, out any) error {
	addr := c.Addr
	if addr == "" {
		addr = DefaultLocalAPI()
	}
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	base := "http://" + addr
	if strings.HasPrefix(addr, "/") {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", addr)
		}
		base = "http://meshnet"
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	if tok := readLocalToken(); tok != "" {
		req.Header.Set(localTokenHeader, tok)
	}
	hc := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	res, err := hc.Do(req)
	if err != nil {
		var oe *net.OpError
		if errors.As(err, &oe) && oe.Op == "dial" {
			return ErrNotRunning
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&e)
		if e.Error == "" {
			e.Error = res.Status
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

// Status 查询客户端状态。
func (c *LocalClient) Status(ctx context.Context) (*Status, error) {
	var st Status
	if err := c.do(ctx, "GET", "/status", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Up 连接（清除"已断开"标记）。
func (c *LocalClient) Up(ctx context.Context) error { return c.do(ctx, "POST", "/up", nil, nil) }

// Down 断开连接，之后不自动重连，直到再次 Up。
func (c *LocalClient) Down(ctx context.Context) error { return c.do(ctx, "POST", "/down", nil, nil) }

// SetPrefs 修改设置（子网路由），返回修改后的状态。
func (c *LocalClient) SetPrefs(ctx context.Context, p Prefs) (*Status, error) {
	if p.AdvertiseRoutes != nil && *p.AdvertiseRoutes == nil {
		// 清空网段要发送 []：nil 切片会编码成 null，旧版后台服务会把它当成"不修改"
		p.AdvertiseRoutes = &[]netip.Prefix{}
	}
	var st Status
	if err := c.do(ctx, "POST", "/prefs", p, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// InstallUpdate 让后台服务下载并安装最新版本，返回要安装的版本。
// 安装在后台进行，完成后服务自动重启；进度见 Status 的 Installing / InstallError。
func (c *LocalClient) InstallUpdate(ctx context.Context) (string, error) {
	var r struct {
		Version string `json:"version"`
	}
	if err := c.do(ctx, "POST", "/update/install", nil, &r); err != nil {
		return "", err
	}
	return r.Version, nil
}

// Logout 注销本设备。
func (c *LocalClient) Logout(ctx context.Context) error {
	return c.do(ctx, "POST", "/logout", nil, nil)
}

// Login 发起浏览器授权登录，返回需要打开的网址与授权码；之后用 Status 查看是否完成。
// server 为空时使用已保存的服务器或默认服务器。
func (c *LocalClient) Login(ctx context.Context, server string) (*AuthPrompt, error) {
	var ap AuthPrompt
	if err := c.do(ctx, "POST", "/login", map[string]string{"server": server}, &ap); err != nil {
		return nil, err
	}
	return &ap, nil
}

// Messages 获取消息中心的公告列表。
func (c *LocalClient) Messages(ctx context.Context) (*protocol.MessagesResponse, error) {
	var r protocol.MessagesResponse
	if err := c.do(ctx, "GET", "/messages", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// MarkRead 把公告标记为已读（ids 为空表示全部），返回最新的公告列表。
func (c *LocalClient) MarkRead(ctx context.Context, ids []int64) (*protocol.MessagesResponse, error) {
	var r protocol.MessagesResponse
	if err := c.do(ctx, "POST", "/messages/read", protocol.MessagesReadRequest{IDs: ids}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Links 获取同账号设备之间的连接情况。
func (c *LocalClient) Links(ctx context.Context) (*protocol.LinksResponse, error) {
	var r protocol.LinksResponse
	if err := c.do(ctx, "GET", "/links", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Ping 检测本机到对端（设备名、域名或虚拟 IP）的延迟，count 为 0 时发 5 个探测包。
func (c *LocalClient) Ping(ctx context.Context, peer string, count int) (*PingResult, error) {
	var r PingResult
	if err := c.do(ctx, "POST", "/ping", map[string]any{"peer": peer, "count": count}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// GetStatus 通过本地接口查询客户端状态（addr 为空时用默认地址）。
func GetStatus(ctx context.Context, addr string) (*Status, error) {
	return (&LocalClient{Addr: addr}).Status(ctx)
}

// netMap 返回最近一次的网络地图（还没有时为 nil）。
func (e *engine) netMap() *protocol.NetMap {
	e.status.mu.Lock()
	defer e.status.mu.Unlock()
	return e.status.nm
}

// RelaySummary 返回中继连接情况的简短描述，如"已连接，常驻 香港 35ms（主服务器 120ms）"。
func (s *Status) RelaySummary() string {
	if !s.RelayConnected {
		return "未连接（正在重连）"
	}
	if len(s.Relays) == 0 {
		return "已连接"
	}
	var home string
	var others []string
	for _, r := range s.Relays {
		lat := "测速中"
		if r.LatencyMs > 0 {
			lat = fmt.Sprintf("%.0fms", r.LatencyMs)
		}
		if r.Home {
			home = r.Name + " " + lat
		} else {
			others = append(others, r.Name+" "+lat)
		}
	}
	out := "已连接，常驻 " + home
	if len(others) > 0 {
		out += "（" + strings.Join(others, "，") + "）"
	}
	return out
}
