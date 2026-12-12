// 端到端测试：启动控制面 + 中继，多个客户端用用户态网络栈（netstack）代替系统虚拟网卡，
// 因此不需要 root 权限，就能验证"同账号登录 → 分配 IP → 经中继 WireGuard 加密互通"的完整链路。
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/control"
	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/magicsock"
	"github.com/5ibug/meshnet/internal/protocol"
)

type testNode struct {
	t      *testing.T
	name   string
	opts   client.Options
	cancel context.CancelFunc
	done   chan error

	mu  sync.Mutex
	net *netstack.Net
	nm  *protocol.NetMap
	ms  *magicsock.Conn
}

func (n *testNode) start() {
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel = cancel
	n.done = make(chan error, 1)
	if n.opts.LocalAPI != "" {
		// 带本地接口时用 Backend 运行（与前台 meshnet up / 系统服务相同）
		go func() {
			if _, err := client.EnsureLogin(ctx, &n.opts); err != nil {
				n.done <- err
				return
			}
			n.done <- client.NewBackend(n.opts).Run(ctx)
		}()
		return
	}
	go func() { n.done <- client.Run(ctx, n.opts) }()
}

func (n *testNode) stop() {
	n.cancel()
	select {
	case err := <-n.done:
		if err != nil {
			n.t.Errorf("%s 退出错误: %v", n.name, err)
		}
	case <-time.After(10 * time.Second):
		n.t.Fatalf("%s 未能在 10 秒内退出", n.name)
	}
}

func (n *testNode) netstack() *netstack.Net {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.net
}

// waitFor 等待网络地图满足条件。
func (n *testNode) waitFor(desc string, cond func(*protocol.NetMap) bool) *protocol.NetMap {
	n.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		nm := n.nm
		n.mu.Unlock()
		if nm != nil && cond(nm) {
			return nm
		}
		time.Sleep(50 * time.Millisecond)
	}
	n.t.Fatalf("%s: 等待超时: %s", n.name, desc)
	return nil
}

func newNode(t *testing.T, serverURL, user, password, name string, logf func(string, ...any)) *testNode {
	n := &testNode{t: t, name: name}
	n.opts = client.Options{
		StatePath: filepath.Join(t.TempDir(), name+".json"),
		ServerURL: serverURL,
		User:      user,
		Password:  password,
		Hostname:  name,
		MakeTUN: func(self netip.Addr, _ netip.Prefix, mtu int) (tun.Device, error) {
			tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{self}, nil, mtu)
			n.mu.Lock()
			n.net = tnet
			n.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return newSafeTUN(tdev, tnet), nil
		},
		OnNetMap: func(nm *protocol.NetMap) {
			n.mu.Lock()
			n.nm = nm
			n.mu.Unlock()
		},
		Logf: func(f string, a ...any) { logf("["+name+"] "+f, a...) },
		// 默认只走中继；P2P 测试用 enableDirect 打开
		DisableDirect: true,
		OnConn: func(c *magicsock.Conn) {
			n.mu.Lock()
			n.ms = c
			n.mu.Unlock()
		},
	}
	return n
}

// enableDirect 打开 P2P：只在回环地址上监听、不访问外网 STUN。
func (n *testNode) enableDirect() *testNode {
	n.opts.DisableDirect = false
	n.opts.DisableSTUN = true
	n.opts.ListenAddr = "127.0.0.1:0"
	return n
}

// enableDirect6 与 enableDirect 相同，但只在 IPv6 回环地址上监听。
func (n *testNode) enableDirect6() *testNode {
	n.enableDirect()
	n.opts.ListenAddr = "[::1]:0"
	return n
}

func (n *testNode) conn() *magicsock.Conn {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ms
}

func peerOnline(name string) func(*protocol.NetMap) bool {
	return func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == name && p.Online {
				return true
			}
		}
		return false
	}
}

func peerIP(nm *protocol.NetMap, name string) netip.Addr {
	for _, p := range nm.Peers {
		if p.Name == name {
			return p.IP
		}
	}
	return netip.Addr{}
}

// echoServer 在 netstack 上监听 TCP 端口，把收到的数据原样发回。
func echoServer(t *testing.T, tnet *netstack.Net, ip netip.Addr, port uint16) net.Listener {
	ln, err := tnet.ListenTCPAddrPort(netip.AddrPortFrom(ip, port))
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln
}

// roundTrip 通过虚拟网络连接对端的 echo 服务，发送 size 字节并校验回显。
func roundTrip(t *testing.T, tnet *netstack.Net, dst netip.AddrPort, size int) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	c, err := tnet.DialContextTCPAddrPort(ctx, dst)
	if err != nil {
		t.Fatalf("经虚拟网络连接 %v 失败: %v", dst, err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))

	payload := make([]byte, size)
	rand.Read(payload)
	go c.Write(payload)
	got := make([]byte, size)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("读取回显失败: %v", err)
	}
	if sha256.Sum256(got) != sha256.Sum256(payload) || !bytes.Equal(got[:16], payload[:16]) {
		t.Fatal("回显数据不一致")
	}
	return time.Since(start)
}

// resolveMagic 从 netstack 向 MagicDNS 地址发送 A 记录查询。
func resolveMagic(t *testing.T, tnet *netstack.Net, prefix netip.Prefix, name string) netip.Addr {
	t.Helper()
	conn, err := tnet.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(protocol.MagicDNSIP(prefix), 53))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, RecursionDesired: true})
	b.StartQuestions()
	b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	q, _ := b.Finish()
	conn.Write(q)
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("MagicDNS 无应答: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:n]); err != nil || len(msg.Answers) != 1 {
		t.Fatalf("MagicDNS 应答异常: %v %+v", err, msg)
	}
	return netip.AddrFrom4(msg.Answers[0].Body.(*dnsmessage.AResource).A)
}

// newControl 启动控制服务并预先创建账号（name, password 成对传入）。客户端不能注册账号。
func newControl(t *testing.T, logf func(string, ...any), accounts ...string) *control.Server {
	t.Helper()
	srv, err := control.New(control.Options{Logf: logf})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(accounts); i += 2 {
		if err := srv.CreateUser(accounts[i], accounts[i+1], false); err != nil {
			t.Fatal(err)
		}
	}
	return srv
}

func TestMeshOverRelay(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "alice", "secret123", "carol", "carolpass")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. 同一账号的两台设备登录
	winPC := newNode(t, ts.URL, "alice", "secret123", "win-pc", logf)
	macMini := newNode(t, ts.URL, "alice", "secret123", "mac-mini", logf)
	winPC.start()
	defer func() { winPC.cancel() }()
	macMini.start()

	nm := winPC.waitFor("mac-mini 上线", peerOnline("mac-mini"))
	macIP := peerIP(nm, "mac-mini")
	winIP := nm.Self.IP
	t.Logf("win-pc=%v mac-mini=%v", winIP, macIP)
	if !macIP.IsValid() || macIP == winIP {
		t.Fatalf("IP 分配异常: %v %v", winIP, macIP)
	}
	macMini.waitFor("win-pc 上线", peerOnline("win-pc"))

	// MagicDNS：经虚拟网卡查询 mac-mini.mesh
	if got := resolveMagic(t, winPC.netstack(), nm.Prefix, "mac-mini.mesh."); got != macIP {
		t.Fatalf("MagicDNS 解析 mac-mini.mesh 得到 %v，期望 %v", got, macIP)
	}

	// 2. 经中继的 WireGuard 隧道互通：小数据 + 2MB 大数据
	ln := echoServer(t, macMini.netstack(), macIP, 7000)
	rtt := roundTrip(t, winPC.netstack(), netip.AddrPortFrom(macIP, 7000), 64)
	t.Logf("64B 往返耗时 %v（含 WireGuard 握手）", rtt)
	d := roundTrip(t, winPC.netstack(), netip.AddrPortFrom(macIP, 7000), 2<<20)
	t.Logf("2MB 回显耗时 %v", d)
	ln.Close()

	// 3. 其他账号看不到 alice 的设备
	carol := newNode(t, ts.URL, "carol", "carolpass", "carol-pc", logf)
	carol.start()
	cnm := carol.waitFor("carol 登录", func(*protocol.NetMap) bool { return true })
	if len(cnm.Peers) != 0 {
		t.Fatalf("carol 不应看到其他账号的设备: %+v", cnm.Peers)
	}
	if cnm.Self.IP != winIP {
		t.Logf("carol 的 IP=%v（各账号网络独立，IP 可以重复）", cnm.Self.IP)
	}
	carol.stop()

	// 4. 错误密码无法登录
	bad := newNode(t, ts.URL, "alice", "wrong-password", "hacker", logf)
	if err := client.Run(context.Background(), bad.opts); err == nil {
		t.Fatal("错误密码竟然登录成功")
	} else {
		t.Logf("错误密码被拒绝: %v", err)
	}

	// 5. mac-mini 断开 → win-pc 看到离线；重新启动（复用本地状态）→ IP 不变、恢复互通
	macMini.stop()
	winPC.waitFor("mac-mini 离线", func(nm *protocol.NetMap) bool { return !peerOnline("mac-mini")(nm) })
	macMini.opts.Password = "" // 已登录过，不需要密码
	macMini.start()
	nm = winPC.waitFor("mac-mini 重新上线", peerOnline("mac-mini"))
	if got := peerIP(nm, "mac-mini"); got != macIP {
		t.Fatalf("重连后 IP 改变: %v -> %v", macIP, got)
	}
	ln = echoServer(t, macMini.netstack(), macIP, 7001)
	defer ln.Close()
	roundTrip(t, winPC.netstack(), netip.AddrPortFrom(macIP, 7001), 4096)

	// 6. 注销 mac-mini → 从 win-pc 的设备列表中消失
	macMini.stop()
	st, err := client.LoadState(macMini.opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Logout(context.Background(), st.Server, st.Token); err != nil {
		t.Fatal(err)
	}
	winPC.waitFor("mac-mini 被移除", func(nm *protocol.NetMap) bool { return !peerIP(nm, "mac-mini").IsValid() })

	winPC.stop()
	fmt.Println()
}

// 经 HTTPS 部署时：控制面 API 与中继（TLS 上的连接接管）都要正常工作。
func TestMeshOverTLS(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "bob", "bobpass1")
	ts := httptest.NewUnstartedServer(srv)
	ts.EnableHTTP2 = false
	ts.StartTLS()
	defer ts.Close()

	// 让客户端信任测试证书（生产环境使用系统根证书）
	dt := http.DefaultTransport.(*http.Transport)
	oldTLS := dt.TLSClientConfig
	dt.TLSClientConfig = ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer func() { dt.TLSClientConfig = oldTLS }()

	a := newNode(t, ts.URL, "bob", "bobpass1", "laptop", logf)
	b := newNode(t, ts.URL, "bob", "bobpass1", "desktop", logf)
	a.start()
	b.start()
	nm := a.waitFor("desktop 上线", peerOnline("desktop"))
	b.waitFor("laptop 上线", peerOnline("laptop"))
	ip := peerIP(nm, "desktop")
	ln := echoServer(t, b.netstack(), ip, 7100)
	defer ln.Close()
	d := roundTrip(t, a.netstack(), netip.AddrPortFrom(ip, 7100), 1<<20)
	t.Logf("HTTPS 中继 1MB 回显耗时 %v", d)
	a.stop()
	b.stop()
}

func peerKey(nm *protocol.NetMap, name string) key.Public {
	for _, p := range nm.Peers {
		if p.Name == name {
			return p.NodeKey
		}
	}
	return key.Public{}
}

// waitPath 一边在后台产生流量（P2P 探测只在有流量时进行）一边等待路径变为期望状态。
func waitPath(t *testing.T, from *testNode, to key.Public, dst netip.AddrPort, wantDirect bool, timeout time.Duration) {
	t.Helper()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if c, err := from.netstack().DialContextTCPAddrPort(ctx, dst); err == nil {
				c.Write([]byte("x"))
				c.Close()
			}
			cancel()
			time.Sleep(200 * time.Millisecond)
		}
	}()
	deadline := time.Now().Add(timeout)
	for {
		if _, _, direct := from.conn().Path(to); direct == wantDirect {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v 内路径未变为 direct=%v", from.name, timeout, wantDirect)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// P2P：两端都能直连时自动打洞成功，数据不再经过中继；直连中断后自动退回中继，恢复后重新直连。
func TestMeshDirect(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "dave", "davepass")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	a := newNode(t, ts.URL, "dave", "davepass", "office", logf).enableDirect()
	b := newNode(t, ts.URL, "dave", "davepass", "home", logf).enableDirect()
	// 本地状态接口（Unix 套接字路径有长度限制，放在 /tmp 下）
	sockDir, err := os.MkdirTemp("/tmp", "mn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	a.opts.LocalAPI = filepath.Join(sockDir, "a.sock")
	if runtime.GOOS == "windows" {
		a.opts.LocalAPI = "127.0.0.1:0" // 测试中不验证 Windows 的本地接口
	}
	a.opts.Version = "test"
	a.start()
	b.start()
	defer a.stop()
	defer b.stop()

	// 候选地址经控制面下发给对端
	nm := a.waitFor("home 上线并上报候选地址", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "home" && p.Online && len(p.Endpoints) > 0 {
				return true
			}
		}
		return false
	})
	bnm := b.waitFor("office 上线", peerOnline("office"))
	bKey, aKey := peerKey(nm, "home"), peerKey(bnm, "office")
	bIP := peerIP(nm, "home")
	ln := echoServer(t, b.netstack(), bIP, 7200)
	defer ln.Close()
	dst := netip.AddrPortFrom(bIP, 7200)

	// 1. 有流量后几秒内建立直连
	start := time.Now()
	waitPath(t, a, bKey, dst, true, 10*time.Second)
	if _, _, ok := b.conn().Path(aKey); !ok {
		waitPath(t, b, aKey, netip.AddrPortFrom(nm.Self.IP, 1), true, 5*time.Second)
	}
	addr, lat, _ := a.conn().Path(bKey)
	t.Logf("直连建立耗时 %v：经 %v，延迟 %v", time.Since(start).Round(time.Millisecond), addr, lat)

	// 本地接口能看到直连状态与 WireGuard 流量
	if runtime.GOOS != "windows" {
		st, err := client.GetStatus(context.Background(), a.opts.LocalAPI)
		if err != nil {
			t.Fatal(err)
		}
		if st.Version != "test" || st.User != "dave" || st.Self.Name != "office" || len(st.Peers) != 1 {
			t.Fatalf("本地状态异常: %+v", st)
		}
		if p := st.Peers[0]; p.Name != "home" || p.Path != "direct" || p.Addr == "" || p.RxBytes == 0 || p.LastHandshake.IsZero() {
			t.Fatalf("对端状态异常: %+v", p)
		}
		if _, err := client.GetStatus(context.Background(), filepath.Join(sockDir, "none.sock")); !errors.Is(err, client.ErrNotRunning) {
			t.Fatalf("没有客户端时应返回 ErrNotRunning，实际 %v", err)
		}
	}

	// 2. 直连后大流量不经过中继
	before := srv.RelayStats()[aKey]
	d := roundTrip(t, a.netstack(), dst, 2<<20)
	after := srv.RelayStats()[aKey]
	relayed := (after.BytesSent - before.BytesSent) + (after.BytesReceived - before.BytesReceived)
	t.Logf("直连 2MB 回显耗时 %v，期间经中继 %d 字节", d, relayed)
	if relayed > 32<<10 {
		t.Fatalf("已直连，但仍有 %d 字节经过中继", relayed)
	}

	// 3. 直连突然中断（例如换网）→ 自动退回中继，业务连接不断
	a.conn().SetBlockUDP(true)
	start = time.Now()
	waitPath(t, a, bKey, dst, false, 15*time.Second)
	roundTrip(t, a.netstack(), dst, 64<<10)
	t.Logf("直连中断后 %v 退回中继，数据正常", time.Since(start).Round(time.Millisecond))

	// 4. 网络恢复 → 重新直连
	a.conn().SetBlockUDP(false)
	start = time.Now()
	waitPath(t, a, bKey, dst, true, 40*time.Second)
	t.Logf("网络恢复后 %v 重新直连", time.Since(start).Round(time.Millisecond))
}

// IPv6：两端只有 IPv6 地址时也能直连，数据不经过中继。
func TestMeshDirectIPv6(t *testing.T) {
	if pc, err := net.ListenPacket("udp", "[::1]:0"); err != nil {
		t.Skipf("本机没有 IPv6 回环地址: %v", err)
	} else {
		pc.Close()
	}
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "erin", "erinpass")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	a := newNode(t, ts.URL, "erin", "erinpass", "v6a", logf).enableDirect6()
	b := newNode(t, ts.URL, "erin", "erinpass", "v6b", logf).enableDirect6()
	a.start()
	b.start()
	defer a.stop()
	defer b.stop()

	nm := a.waitFor("v6b 上线并上报 IPv6 候选地址", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "v6b" && p.Online && len(p.Endpoints) > 0 && p.Endpoints[0].Addr().Is6() {
				return true
			}
		}
		return false
	})
	b.waitFor("v6a 上线", peerOnline("v6a"))
	bKey := peerKey(nm, "v6b")
	bIP := peerIP(nm, "v6b")
	ln := echoServer(t, b.netstack(), bIP, 7300)
	defer ln.Close()
	dst := netip.AddrPortFrom(bIP, 7300)

	waitPath(t, a, bKey, dst, true, 10*time.Second)
	addr, lat, _ := a.conn().Path(bKey)
	if !addr.Addr().Is6() {
		t.Fatalf("直连地址应为 IPv6，实际 %v", addr)
	}
	t.Logf("IPv6 直连：经 %v，延迟 %v", addr, lat)

	aKey := peerKey(b.waitFor("v6a 在线", peerOnline("v6a")), "v6a")
	before := srv.RelayStats()[aKey]
	roundTrip(t, a.netstack(), dst, 1<<20)
	after := srv.RelayStats()[aKey]
	if relayed := (after.BytesSent - before.BytesSent) + (after.BytesReceived - before.BytesReceived); relayed > 32<<10 {
		t.Fatalf("已经 IPv6 直连，但仍有 %d 字节经过中继", relayed)
	}
}

func peerCopies(n *testNode, k key.Public) int {
	for _, ps := range n.conn().PeerStatus() {
		if ps.NodeKey == k {
			return max(ps.Copies, 1)
		}
	}
	return 0
}

// 丢包线路：中等丢包时保持直连并多倍发包；丢包过半改走中继；恢复后回到直连、发 1 份。
func TestMeshDirectLossy(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "fay", "faypass1")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	a := newNode(t, ts.URL, "fay", "faypass1", "site-a", logf).enableDirect()
	b := newNode(t, ts.URL, "fay", "faypass1", "site-b", logf).enableDirect()
	a.start()
	b.start()
	defer a.stop()
	defer b.stop()
	nm := a.waitFor("site-b 上线并上报候选地址", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "site-b" && p.Online && len(p.Endpoints) > 0 {
				return true
			}
		}
		return false
	})
	bnm := b.waitFor("site-a 上线", peerOnline("site-a"))
	bKey, aKey, bIP := peerKey(nm, "site-b"), peerKey(bnm, "site-a"), peerIP(nm, "site-b")
	ln := echoServer(t, b.netstack(), bIP, 7400)
	defer ln.Close()
	dst := netip.AddrPortFrom(bIP, 7400)
	waitPath(t, a, bKey, dst, true, 10*time.Second)

	// 1. 单向丢包约 10%（与真机测到的跨网络线路相近）：保持直连，改为多倍发包
	a.conn().SetUDPLoss(0.05)
	b.conn().SetUDPLoss(0.05)
	plain := roundTrip(t, a.netstack(), dst, 256<<10)
	// 两端各自统计；丢包移出窗口后会回到 1 份，所以分别检查"曾经启用过"
	deadline := time.Now().Add(60 * time.Second)
	var aDup, bDup bool
	for !aDup || !bDup {
		if time.Now().After(deadline) {
			t.Fatalf("丢包线路上未启用多倍发包: a=%v b=%v", aDup, bDup)
		}
		roundTrip(t, a.netstack(), dst, 1024)
		aDup = aDup || peerCopies(a, bKey) >= 2
		bDup = bDup || peerCopies(b, aKey) >= 2
	}
	if _, _, ok := a.conn().Path(bKey); !ok {
		t.Fatal("中等丢包不应放弃直连")
	}
	dup := roundTrip(t, a.netstack(), dst, 256<<10)
	t.Logf("单向约 10%% 丢包：256KB 回显 发 1 份 %v，启用多倍发包后 %v", plain.Round(time.Millisecond), dup.Round(time.Millisecond))

	// 2. 丢包过半：改走中继，数据正常
	a.conn().SetUDPLoss(0.4)
	b.conn().SetUDPLoss(0.4)
	start := time.Now()
	waitPath(t, a, bKey, dst, false, 40*time.Second)
	// 两端各自判断，可能相差几秒；等对端也改走中继后再测数据
	waitPath(t, b, aKey, netip.AddrPortFrom(nm.Self.IP, 1), false, 40*time.Second)
	t.Logf("丢包过半 %v 后两端都改走中继", time.Since(start).Round(time.Second))
	roundTrip(t, a.netstack(), dst, 256<<10)

	// 3. 恢复：回到直连、发 1 份
	a.conn().SetUDPLoss(0)
	b.conn().SetUDPLoss(0)
	start = time.Now()
	waitPath(t, a, bKey, dst, true, 30*time.Second)
	t.Logf("丢包消失 %v 后改回直连（发 %d 份）", time.Since(start).Round(time.Second), peerCopies(a, bKey))
}

// 对端不支持直连（UDP 被封或旧版客户端）时，一直走中继且通信正常。
func TestMeshDirectFallback(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "erin", "erinpass")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	a := newNode(t, ts.URL, "erin", "erinpass", "new-client", logf).enableDirect()
	b := newNode(t, ts.URL, "erin", "erinpass", "old-client", logf) // DisableDirect
	a.start()
	b.start()
	defer a.stop()
	defer b.stop()
	nm := a.waitFor("old-client 上线", peerOnline("old-client"))
	b.waitFor("new-client 上线", peerOnline("new-client"))
	ip := peerIP(nm, "old-client")
	ln := echoServer(t, b.netstack(), ip, 7300)
	defer ln.Close()
	for range 5 {
		roundTrip(t, a.netstack(), netip.AddrPortFrom(ip, 7300), 32<<10)
		time.Sleep(time.Second)
	}
	if _, _, direct := a.conn().Path(peerKey(nm, "old-client")); direct {
		t.Fatal("对端不支持直连，却显示为直连")
	}
}

// safeTUN 包装 netstack 的虚拟网卡。netstack 的 Close 没有等 gVisor 的协程退出就关闭了发包通道，
// TCP 协程随后发 RST 时偶尔会 "send on closed channel"（上游问题）。
// 这里先关闭协议栈并等它的协程全部退出（期间把发出的包读掉，免得阻塞），再关闭网卡。
type safeTUN struct {
	tun.Device
	stack  *stack.Stack
	closed atomic.Bool
	once   sync.Once
}

func newSafeTUN(dev tun.Device, tnet *netstack.Net) *safeTUN {
	// netstack 没有导出协议栈：测试中用反射取出（字段 stack *stack.Stack）
	f := reflect.ValueOf(tnet).Elem().FieldByName("stack")
	return &safeTUN{Device: dev, stack: (*stack.Stack)(unsafe.Pointer(f.Pointer()))}
}

func (t *safeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	if t.closed.Load() {
		return 0, os.ErrClosed
	}
	return t.Device.Read(bufs, sizes, offset)
}

func (t *safeTUN) Write(bufs [][]byte, offset int) (int, error) {
	if t.closed.Load() {
		return 0, os.ErrClosed
	}
	return t.Device.Write(bufs, offset)
}

func (t *safeTUN) Close() error {
	t.once.Do(func() {
		t.closed.Store(true)
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			bufs, sizes := [][]byte{make([]byte, 65535)}, []int{0}
			for {
				if _, err := t.Device.Read(bufs, sizes, 0); err != nil {
					return
				}
			}
		}()
		t.stack.Close()
		t.stack.Wait()
		t.Device.Close()
		<-drained
	})
	return nil
}
