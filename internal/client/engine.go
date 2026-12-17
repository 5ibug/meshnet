package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/magicsock"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
)

// DefaultServer 是未指定 --server 时使用的服务器（可在编译时用
// -ldflags "-X meshnet/internal/client.DefaultServer=..." 修改）。
var DefaultServer = "https://mesh.5ibug.net"

// DefaultMTU：WireGuard 包外面还要套中继帧/UDP 头，1280 在各种网络下都安全。
const DefaultMTU = 1280

type Options struct {
	StatePath string

	// 登录参数：仅当本地没有有效登录状态，或服务器/用户名与已保存的不同时才使用。
	ServerURL string
	User      string
	Password  string
	Hostname  string
	// MachineID 是宿主提供的设备标识原始值（如手机应用的设备 ID），为空时使用系统的机器 ID，见 machineid.go。
	MachineID string
	// 没有提供 User 和 Password 时使用浏览器授权登录：ShowAuth 负责把网址和授权码告诉用户
	// （打印、打开浏览器等），之后客户端轮询直到用户在网页上批准。
	ShowAuth func(url, code string)
	// PromptPassword 在用密码登录（提供了 User）但没有提供密码时调用。
	PromptPassword func() (string, error)

	MTU     int
	Verbose bool

	// DisableMagicDNS 不修改系统 DNS 设置（MagicDNS 服务本身仍在虚拟网段内应答）。
	DisableMagicDNS bool

	// Service 表示以系统服务方式运行（可以自动安装更新：替换程序后退出，由服务管理器重启）。
	Service bool
	// OnRestart 在自动更新装好新版本、即将退出重启前调用（Windows 服务用它安排重新启动）。
	OnRestart func()

	// LocalAPI 是本地接口的地址（见 DefaultLocalAPI），由 Backend 提供，为空时不提供。
	LocalAPI string

	// onEngine 在引擎启动（非 nil）和停止（nil）时调用，供 Backend 查询运行状态。
	onEngine func(*engine)
	// mid 是发给服务器的设备标识（EnsureLogin 计算）
	mid string
	// Version 是客户端版本，出现在本地接口的状态中。
	Version string

	// P2P 直连相关。ListenAddr 默认 ":41700"；STUNServers 为 nil 时用内置列表。
	ListenAddr    string
	STUNServers   []string
	DisableSTUN   bool
	DisableDirect bool
	// OnConn 在 P2P 连接层创建后调用（测试用）。
	OnConn func(*magicsock.Conn)
	// RelayProbe 测量到中继区域的延迟（测试用；为空时请求 /relay/probe）。
	RelayProbe func(ctx context.Context, url string) (time.Duration, error)
	// SubnetDial 是子网路由转发时连接局域网设备的方法，为空时直接连接（测试用）。
	SubnetDial func(ctx context.Context, network, addr string) (net.Conn, error)

	// LocalAddrs 返回本机各网卡的地址（带网段长度，如 192.168.1.5/24），为空时枚举系统网卡。
	// Android 11 起应用不能枚举网卡，由宿主（ConnectivityManager 的 LinkProperties）提供。
	LocalAddrs func() ([]netip.Prefix, error)

	// UpstreamDNS 返回当前网络的 DNS 服务器。不为空时 MagicDNS 把非 .mesh 的查询转发给它们
	// （用于不能按域名分流、所有查询都交给 MagicDNS 的系统，如 Android）。
	UpstreamDNS func() []netip.AddrPort
	// Protect 在转发 DNS 用的套接字创建后、连接前调用（Android 调用 VpnService.protect，让它不经过 VPN）。
	Protect func(fd int) error

	// MakeTUN 创建并配置虚拟网卡。为空时使用系统虚拟网卡（需要管理员权限）。
	// 测试中用用户态网络栈替代。
	MakeTUN func(self netip.Addr, prefix netip.Prefix, mtu int) (tun.Device, error)
	// OnNetMap 在每次收到新的网络地图后调用。
	OnNetMap func(*protocol.NetMap)
	Logf     func(format string, args ...any)
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	} else {
		log.Printf(format, args...)
	}
}

// EnsureLogin 加载本地状态，必要时向控制面注册（登录）。
func EnsureLogin(ctx context.Context, o *Options) (*State, error) {
	st, err := LoadState(o.StatePath)
	if err != nil {
		return nil, fmt.Errorf("读取状态文件失败: %w", err)
	}
	if o.ServerURL != "" && o.ServerURL != st.Server {
		st.Server, st.Token = strings.TrimRight(o.ServerURL, "/"), ""
	}
	if o.User != "" && o.User != st.User {
		st.User, st.Token = o.User, ""
	}
	if st.PrivateKey.IsZero() {
		if st.PrivateKey, err = key.NewPrivate(); err != nil {
			return nil, err
		}
		st.Token = ""
	}
	hadMID := st.MachineID
	o.mid = machineID(o, st)
	if st.Token != "" {
		if st.MachineID != hadMID {
			if err := st.Save(o.StatePath); err != nil {
				return nil, fmt.Errorf("保存状态失败: %w", err)
			}
		}
		return st, nil
	}

	if st.Server == "" {
		st.Server = DefaultServer
	}
	hostname := o.Hostname
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	var resp *protocol.RegisterResponse
	if o.User != "" || o.Password != "" {
		// 用已有账号的密码登录（适合无浏览器的服务器、脚本）
		if st.User == "" {
			return nil, errors.New("用密码登录时请提供 --user")
		}
		pw := o.Password
		if pw == "" && o.PromptPassword != nil {
			if pw, err = o.PromptPassword(); err != nil {
				return nil, err
			}
		}
		if pw == "" {
			return nil, errors.New("尚未登录：请提供密码")
		}
		resp, err = Register(ctx, st.Server, protocol.RegisterRequest{
			User:      st.User,
			Password:  pw,
			Hostname:  hostname,
			OS:        deviceOS(),
			NodeKey:   st.PrivateKey.Public(),
			MachineID: o.mid,
		})
	} else {
		resp, err = browserLogin(ctx, o, st, hostname)
	}
	if err != nil {
		return nil, fmt.Errorf("登录失败: %w", err)
	}
	if resp.User != "" {
		st.User = resp.User
	}
	st.Token = resp.Token
	if err := st.Save(o.StatePath); err != nil {
		return nil, fmt.Errorf("保存状态失败: %w", err)
	}
	o.logf("登录成功：本机 %s，虚拟 IP %v", resp.Self.Name, resp.Self.IP)
	return st, nil
}

// deviceOS 返回上报给服务器的系统。环境变量 MESHNET_OS 可以指定（只接受认得的值），
// 飞牛 fnOS 应用用它报 "fnos"，网页上显示为 NAS；没有设置时为 runtime.GOOS。
func deviceOS() string {
	if v := os.Getenv("MESHNET_OS"); protocol.ValidOS(v) {
		return v
	}
	return runtime.GOOS
}

// browserLogin 发起浏览器授权，等待用户在网页上批准后返回登录结果。
func browserLogin(ctx context.Context, o *Options, st *State, hostname string) (*protocol.RegisterResponse, error) {
	start, err := AuthStart(ctx, st.Server, protocol.AuthStartRequest{
		Hostname:  hostname,
		OS:        deviceOS(),
		NodeKey:   st.PrivateKey.Public(),
		MachineID: o.mid,
	})
	if err != nil {
		return nil, err
	}
	if o.ShowAuth != nil {
		o.ShowAuth(start.URL, start.Code)
	} else {
		o.logf("请在浏览器中打开 %s 批准本设备登录（授权码 %s）", start.URL, start.Code)
	}
	interval := time.Duration(start.Interval) * time.Second
	if interval < time.Second {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(start.ExpiresIn) * time.Second)
	for {
		resp, err := AuthPoll(ctx, st.Server, protocol.AuthPollRequest{Code: start.Code, NodeKey: st.PrivateKey.Public()})
		if err == nil {
			return resp, nil
		}
		if !errors.Is(err, errAuthPending) {
			// 网络抖动时继续等待，其他错误（拒绝、过期）直接返回
			var se *statusError
			if errors.Is(err, ErrAuthDenied) || errors.Is(err, ErrAuthExpired) || errors.As(err, &se) || ctx.Err() != nil {
				return nil, err
			}
			o.logf("查询授权结果失败（稍后重试）: %v", err)
		}
		if time.Now().After(deadline) {
			return nil, ErrAuthExpired
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Run 登录、创建虚拟网卡、启动 WireGuard，并持续同步网络地图，直到 ctx 结束。
func Run(ctx context.Context, o Options) error {
	if o.MTU == 0 {
		o.MTU = DefaultMTU
	}
	st, err := EnsureLogin(ctx, &o)
	if err != nil {
		return err
	}

	nm, err := FetchNetMap(ctx, st.Server, st.Token, 0)
	if errors.Is(err, ErrUnauthorized) {
		st.Token = ""
		st.Save(o.StatePath)
		return errRemoved
	}
	if err != nil {
		return fmt.Errorf("获取网络信息失败: %w", err)
	}

	makeTUN := o.MakeTUN
	if makeTUN == nil {
		makeTUN = createOSTUN
	}
	tdev, err := makeTUN(nm.Self.IP, nm.Prefix, o.MTU)
	if err != nil {
		return fmt.Errorf("创建虚拟网卡失败（需要管理员/root 权限）: %w", err)
	}
	dns := newMagicDNS(nm.Prefix)
	dns.upstream, dns.protect = o.UpstreamDNS, o.Protect
	tunName, _ := tdev.Name()
	tdev = wrapLoopback(tdev, nm.Self.IP, dns)
	sub := newSubnetForwarder(o.MTU, o.SubnetDial, o.logf)
	selfIP := nm.Self.IP
	sub.self.Store(&selfIP) // 回应延迟检测要用（apply 时也会更新）
	defer sub.close()
	tdev = wrapSubnet(tdev, sub, o.MTU)
	var dnsErr string
	if o.MakeTUN == nil && !o.DisableMagicDNS {
		if undo, err := configureDNS(tunName, dns.ip, dns.suffix); err != nil {
			dnsErr = err.Error()
			o.logf("MagicDNS 未启用: %v", err)
		} else {
			defer undo()
			o.logf("MagicDNS 已启用：可以用 设备名.%s 访问其他设备", dns.suffix)
		}
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// 本进程的会话 ID：对端看到它变化，就知道本机重启过，会丢弃旧会话立即重新握手。
	reportNow := make(chan struct{}, 1)
	triggerReport := func() {
		select {
		case reportNow <- struct{}{}:
		default:
		}
	}
	rc := relay.NewManager(relay.ManagerOptions{
		ServerURL: st.Server,
		Token:     st.Token,
		Session:   randomSession(),
		Ticket: func(ctx context.Context) (*protocol.RelayTicketResponse, error) {
			return RelayTicket(ctx, st.Server, st.Token)
		},
		OnChange: triggerReport,
		Logf:     o.logf,
		Probe:    o.RelayProbe,
	})
	go func() {
		if err := rc.Run(ctx); errors.Is(err, relay.ErrUnauthorized) {
			cancel(ErrUnauthorized)
		}
	}()

	ms, err := magicsock.New(magicsock.Options{
		PrivateKey:      st.PrivateKey,
		Relay:           rc,
		ListenAddr:      o.ListenAddr,
		STUNServers:     o.STUNServers,
		DisableSTUN:     o.DisableSTUN,
		DisableDirect:   o.DisableDirect,
		ExcludePrefixes: []netip.Prefix{nm.Prefix},
		OnChange:        triggerReport,
		LocalAddrs:      o.LocalAddrs,
		Logf:            o.logf,
	})
	if err != nil {
		return err
	}
	defer ms.Close()
	if o.OnConn != nil {
		o.OnConn(ms)
	}
	if ms.Port() != 0 {
		o.logf("P2P 端口: UDP %d", ms.Port())
	}

	logger := &device.Logger{
		Verbosef: func(string, ...any) {},
		Errorf:   func(f string, a ...any) { o.logf("wireguard: "+f, a...) },
	}
	if o.Verbose {
		logger.Verbosef = func(f string, a ...any) { o.logf("wireguard: "+f, a...) }
	}
	wg := device.NewDevice(tdev, ms.Bind(), logger)
	defer wg.Close()
	if err := wg.IpcSet("private_key=" + st.PrivateKey.Hex() + "\n"); err != nil {
		return err
	}
	if err := wg.Up(); err != nil {
		return err
	}

	e := &engine{opts: &o, wg: wg, ms: ms, rc: rc, runCtx: ctx, stop: cancel, dns: dns, sub: sub, tunName: tunName, reportNow: reportNow,
		peers: map[key.Public]peerConf{}, osRoutes: map[netip.Prefix]bool{}}
	e.status.st, e.status.version, e.status.started, e.status.dnsErr = st, o.Version, time.Now(), dnsErr
	e.status.lastSync = time.Now() // 启动时刚取到网络地图
	e.prefs.advertise, e.prefs.accept = st.AdvertiseRoutes, !st.NoAcceptRoutes
	// 网络地图长轮询中重试应用失败的配置（见下方循环）
	var retry applyRetry
	if err := e.apply(nm); err != nil {
		if !errors.Is(err, errPartialApply) {
			return err
		}
		// 个别系统设置（如子网路由）没生效不影响连接，稍后重试
		wait := retry.failed(nm, time.Now())
		o.logf("网络配置未完全生效: %v，%v 后重试", err, wait)
	}
	if o.onEngine != nil {
		o.onEngine(e)
		defer o.onEngine(nil)
	}

	go e.reportLoop(ctx, st, reportNow)
	go e.messageLoop(ctx, st)
	go e.netmonLoop(ctx)

	self := struct {
		IP     netip.Addr
		Prefix netip.Prefix
	}{nm.Self.IP, nm.Prefix}

	// 网络地图长轮询。应用失败（如系统路由没加上）时按退避间隔重试同一份配置，期间照常接收新配置。
	since := nm.Version
	for {
		if pending := retry.due(time.Now()); pending != nil {
			if err := e.apply(pending); err != nil {
				wait := retry.failed(pending, time.Now())
				o.logf("网络配置仍未完全生效: %v，%v 后重试", err, wait)
			} else {
				retry.succeeded()
				o.logf("网络配置已全部生效")
			}
		}
		// 每次长轮询用独立的 ctx：网络变化时取消它，立即用新连接重新请求；有待重试的配置时到点也取消
		pollCtx, pollCancel := context.WithCancel(ctx)
		e.setPollCancel(pollCancel)
		var retryTimer *time.Timer
		if at, ok := retry.at(); ok {
			retryTimer = time.AfterFunc(time.Until(at), pollCancel)
		}
		nm, err := FetchNetMap(pollCtx, st.Server, st.Token, since)
		interrupted := pollCtx.Err() != nil
		if retryTimer != nil {
			retryTimer.Stop()
		}
		pollCancel()
		if interrupted && ctx.Err() == nil {
			continue
		}
		if ctx.Err() != nil {
			if c := context.Cause(ctx); errors.Is(c, ErrUnauthorized) {
				return c
			}
			return nil
		}
		if errors.Is(err, ErrUnauthorized) {
			return err
		}
		e.setSync(err)
		if err != nil {
			o.logf("同步网络信息失败: %v，5 秒后重试", err)
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		if nm == nil {
			continue // 长轮询超时，无变化
		}
		since = nm.Version
		if nm.Self.IP != self.IP || nm.Prefix != self.Prefix {
			// 账号的虚拟网段改了（本机换了虚拟 IP）：虚拟网卡的地址只在创建时设置，重新连接以使用新地址
			o.logf("本机虚拟 IP 变为 %v（网段 %v），重新连接", nm.Self.IP, nm.Prefix)
			return errReconfigure
		}
		if err := e.apply(nm); err != nil {
			wait := retry.failed(nm, time.Now())
			o.logf("应用网络配置失败: %v，%v 后重试", err, wait)
		} else {
			retry.succeeded()
		}
	}
}

// applyRetry 记录应用失败、等待重试的网络地图。重试间隔从 5 秒起翻倍，最长 5 分钟；收到新的网络地图后改为重试新的那份。
type applyRetry struct {
	pending *protocol.NetMap
	wait    time.Duration
	next    time.Time
}

const (
	applyRetryMin = 5 * time.Second
	applyRetryMax = 5 * time.Minute
)

func (r *applyRetry) failed(nm *protocol.NetMap, now time.Time) time.Duration {
	r.pending = nm
	r.wait = min(max(r.wait*2, applyRetryMin), applyRetryMax)
	r.next = now.Add(r.wait)
	return r.wait
}

func (r *applyRetry) succeeded() { *r = applyRetry{} }

// due 返回到了重试时间的网络地图，没有时返回 nil。
func (r *applyRetry) due(now time.Time) *protocol.NetMap {
	if r.pending == nil || now.Before(r.next) {
		return nil
	}
	return r.pending
}

func (r *applyRetry) at() (time.Time, bool) { return r.next, r.pending != nil }

type engine struct {
	opts   *Options
	wg     *device.Device
	ms     *magicsock.Conn
	rc     *relay.Manager
	runCtx context.Context // 引擎运行期间的 ctx（apply 中启动后台任务用）
	stop   context.CancelCauseFunc
	dns    *magicDNS
	status statusSource
	peers  map[key.Public]peerConf
	names  map[key.Public]string

	pollMu     sync.Mutex
	pollCancel context.CancelFunc

	// 子网路由
	sub       *subnetForwarder
	tunName   string
	reportNow chan struct{}
	applyMu   sync.Mutex // apply 与 reapplyRoutes 互斥
	lastNM    *protocol.NetMap
	osRoutes  map[netip.Prefix]bool // 已添加到系统路由表的网段
	prefs     struct {
		sync.Mutex
		advertise []netip.Prefix
		accept    bool
	}
	routeNotes map[netip.Prefix]string // 对端转发、但本机没有使用的网段及原因（状态显示用）

	msgs messageCache // 消息中心（公告）

	netChg struct {
		sync.Mutex
		pending bool   // 宿主通知的网络变化正在等待合并
		fp      string // 上次重建连接时的本机地址指纹（netmonLoop 据此发现变化）
	}
}

func (e *engine) setPollCancel(f context.CancelFunc) {
	e.pollMu.Lock()
	e.pollCancel = f
	e.pollMu.Unlock()
}

func (e *engine) cancelPoll() {
	e.pollMu.Lock()
	if e.pollCancel != nil {
		e.pollCancel()
	}
	e.pollMu.Unlock()
}

const (
	reportInterval = time.Minute     // 即使没有变化也定期上报（供管理后台展示）
	stunInterval   = 2 * time.Minute // 定期重新探测公网地址（NAT 映射可能变化）
	netmonInterval = 5 * time.Second
)

// reportLoop 收集本机候选地址并上报控制面；候选地址或连接方式变化时立即上报。
func (e *engine) reportLoop(ctx context.Context, st *State, trigger <-chan struct{}) {
	e.ms.UpdateEndpoints(ctx)
	var last []byte
	var lastAt time.Time
	report := func() {
		req := protocol.ReportRequest{Endpoints: e.ms.Endpoints(), NAT: e.ms.NAT(), IPv6: e.ms.IPv6(), Routes: e.advertised(), Peers: e.ms.PeerStatus(), PortMap: e.ms.PortMap(), Version: e.status.version,
			HomeRelay: e.rc.Home(), RelayLatency: e.rc.Latencies(), OS: deviceOS(), MachineID: e.opts.mid}
		if req.Endpoints == nil {
			req.Endpoints = []netip.AddrPort{}
		}
		b, _ := json.Marshal(req)
		if bytes.Equal(b, last) && time.Since(lastAt) < reportInterval {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := Report(rctx, st.Server, st.Token, req); err != nil {
			if errors.Is(err, ErrUnauthorized) {
				e.stop(err) // 令牌失效：结束引擎，由 Run 返回 ErrUnauthorized
				return
			}
			if ctx.Err() == nil {
				e.opts.logf("上报连接状态失败: %v", err)
			}
			return
		}
		if !bytes.Equal(b, last) && e.opts.Verbose {
			e.opts.logf("本机候选地址: %v（NAT: %s，IPv6: %s）", req.Endpoints, natName(req.NAT), ipv6Name(req.IPv6))
		}
		last, lastAt = b, time.Now()
	}
	report()
	stunT := time.NewTicker(stunInterval)
	defer stunT.Stop()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			// 稍等片刻，把短时间内的多次变化合并成一次上报
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		case <-stunT.C:
			e.ms.UpdateEndpoints(ctx)
		case <-t.C:
		}
		report()
	}
}

// netmonLoop 检测网络变化（网卡地址变化、休眠唤醒），变化后立即重建连接，不必等各种超时。
func (e *engine) netmonLoop(ctx context.Context) {
	e.setFingerprint(e.ms.LocalFingerprint())
	last := time.Now()
	t := time.NewTicker(netmonInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			// Round(0) 去掉单调时钟，得到墙上时间差；系统休眠期间单调时钟不走，墙上时间会跳变
			slept := now.Round(0).Sub(last.Round(0)) > 3*netmonInterval
			last = now
			if !slept && e.ms.LocalFingerprint() == e.fingerprint() {
				continue
			}
			if slept {
				e.opts.logf("检测到系统休眠唤醒，重新建立连接")
			} else {
				e.opts.logf("检测到网络变化，重新建立连接")
			}
			e.resetNetwork()
		}
	}
}

func (e *engine) fingerprint() string {
	e.netChg.Lock()
	defer e.netChg.Unlock()
	return e.netChg.fp
}

func (e *engine) setFingerprint(fp string) {
	e.netChg.Lock()
	e.netChg.fp = fp
	e.netChg.Unlock()
}

// resetNetwork 在网络变化后立即重建连接：丢弃旧路径、重连中继、重发长轮询、重新收集本机地址。
// 同时记下当前的地址指纹，宿主刚通知过的变化不会被定期检测再处理一次。
func (e *engine) resetNetwork() {
	e.setFingerprint(e.ms.LocalFingerprint())
	e.ms.ResetPaths()
	e.rc.Reconnect()
	e.cancelPoll()
	go e.ms.UpdateEndpoints(e.runCtx)
	// 本机所在的局域网可能变了（例如回到家）：重新判断哪些子网路由要用
	go e.reapplyRoutes()
}

// netChangeDelay 合并短时间内的多次网络变化通知（切换网络时系统往往连续通知好几次）。
const netChangeDelay = 300 * time.Millisecond

// networkChanged 由宿主通知网络变化（见 Backend.NetworkChanged），合并后调用 resetNetwork。
func (e *engine) networkChanged() {
	fp := e.ms.LocalFingerprint()
	e.netChg.Lock()
	defer e.netChg.Unlock()
	// 立即记下指纹：合并等待期间 netmonLoop 不会把同一次变化再处理一遍
	e.netChg.fp = fp
	if e.netChg.pending {
		return
	}
	e.netChg.pending = true
	time.AfterFunc(netChangeDelay, func() {
		e.netChg.Lock()
		e.netChg.pending = false
		e.netChg.Unlock()
		if e.runCtx.Err() != nil {
			return
		}
		e.opts.logf("系统通知网络变化，重新建立连接")
		e.resetNetwork()
	})
}

// relaySTUNServers 返回中继节点提供的 STUN 服务器（host:port）。
func relaySTUNServers(regions []protocol.RelayRegion) []string {
	var out []string
	for _, r := range regions {
		if r.STUNPort <= 0 || r.URL == "" {
			continue
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		out = append(out, net.JoinHostPort(u.Hostname(), strconv.Itoa(r.STUNPort)))
	}
	return out
}

func natName(s string) string {
	switch s {
	case "none":
		return "无（公网 IP）"
	case "easy":
		return "锥型，易打洞"
	case "hard":
		return "对称型，难打洞"
	}
	return "未知"
}

func ipv6Name(ok bool) string {
	if ok {
		return "可用"
	}
	return "不可用"
}

type peerConf struct {
	ip netip.Addr
	// session 是最近一次见到的对端会话 ID（对端离线时保留旧值，用来识别"重启后重新上线"）。
	session string
	routes  []netip.Prefix // 经该对端访问的子网路由
}

// apply 把网络地图增量地同步到 WireGuard 的对端列表。
// apply 让 WireGuard、系统路由、MagicDNS 等与网络地图一致，并记录是否完全生效（状态和诊断中显示）。
func (e *engine) apply(nm *protocol.NetMap) error {
	err := e.applyOnce(nm)
	e.status.mu.Lock()
	e.status.applyErr = ""
	if err != nil {
		e.status.applyErr = err.Error()
	}
	e.status.mu.Unlock()
	return err
}

func (e *engine) applyOnce(nm *protocol.NetMap) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	accepted, notes := e.acceptRoutes(nm)
	want := make(map[key.Public]peerConf, len(nm.Peers))
	for _, p := range nm.Peers {
		pc := peerConf{ip: p.IP, session: p.Session, routes: accepted[p.NodeKey]}
		if pc.session == "" {
			pc.session = e.peers[p.NodeKey].session
		}
		want[p.NodeKey] = pc
	}
	var b strings.Builder
	for k, old := range e.peers {
		pc, ok := want[k]
		// 对端被移除，或对端进程重启过（会话 ID 被另一个值替换）：
		// 删除该 peer，丢弃旧的加密会话，下一个包会立即发起新握手（否则要等约 15 秒超时）。
		// 会话 ID 从"未知"变为某个值时不重置，避免打断刚建立的会话。
		if !ok || (old.session != "" && pc.session != old.session) {
			fmt.Fprintf(&b, "public_key=%s\nremove=true\n", k.Hex())
			delete(e.peers, k)
		}
	}
	for k, pc := range want {
		if old, ok := e.peers[k]; ok && old.ip == pc.ip && slices.Equal(old.routes, pc.routes) {
			continue
		}
		// endpoint 填对端公钥，由 relayBind 解析为"经中继发往该设备"。
		fmt.Fprintf(&b, "public_key=%s\nendpoint=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\n",
			k.Hex(), k.Hex(), pc.ip)
		for _, r := range pc.routes {
			fmt.Fprintf(&b, "allowed_ip=%s\n", r)
		}
	}
	if b.Len() > 0 {
		if err := e.wg.IpcSet(b.String()); err != nil {
			return err
		}
	}
	e.peers = want
	e.lastNM = nm
	e.rc.SetNetMap(nm.Relays, nm.Peers)
	if e.ms.SetExtraSTUN(relaySTUNServers(nm.Relays)) && e.runCtx != nil {
		go e.ms.UpdateEndpoints(e.runCtx)
	}
	e.routeNotes = notes
	e.sub.setPrefixes(nm.Self.Routes, nm.Self.IP)
	routeErr := e.syncOSRoutes(accepted)
	e.ms.SetPeers(nm.Peers)
	e.dns.update(nm)
	e.setNetMap(nm)

	e.opts.logf("%s", FormatNetMap(nm, e.pathString))
	if e.opts.OnNetMap != nil {
		e.opts.OnNetMap(nm)
	}
	if routeErr != nil {
		return fmt.Errorf("%w: %w", errPartialApply, routeErr)
	}
	return nil
}

// errPartialApply 表示 WireGuard 配置已更新，但有系统设置（如子网路由）没有生效。
var errPartialApply = errors.New("部分网络配置没有生效")

func randomSession() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *engine) pathString(k key.Public) string {
	if addr, lat, ok := e.ms.Path(k); ok {
		return fmt.Sprintf("在线（直连 %v，%v）", addr, lat.Round(100*time.Microsecond))
	}
	return "在线（中继）"
}

// FormatNetMap 把网络地图格式化为设备列表表格。path 为空时在线设备只显示"在线"。
func FormatNetMap(nm *protocol.NetMap, path func(key.Public) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "网络设备列表（网段 %v）:\n", nm.Prefix)
	fmt.Fprintf(&b, "  %-20s %-15s %-8s %s\n", nm.Self.Name, nm.Self.IP, nm.Self.OS, "本机")
	for _, p := range nm.Peers {
		state := "在线"
		if path != nil && p.Online {
			state = path(p.NodeKey)
		}
		if !p.Online {
			state = "离线"
			if !p.LastSeen.IsZero() {
				state += "，最后在线 " + p.LastSeen.Local().Format("01-02 15:04")
			}
		}
		fmt.Fprintf(&b, "  %-20s %-15s %-8s %s\n", p.Name, p.IP, p.OS, state)
	}
	return strings.TrimRight(b.String(), "\n")
}
