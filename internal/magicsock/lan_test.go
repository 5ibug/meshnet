package magicsock

import (
	"net/netip"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

func TestIsLAN(t *testing.T) {
	c := &Conn{lanPrefixes: []netip.Prefix{
		netip.MustParsePrefix("240e:30a:401:2000::/64"),
		netip.MustParsePrefix("203.0.113.0/24"),
	}}
	for addr, want := range map[string]bool{
		"192.168.2.15":            true,
		"10.1.2.3":                true,
		"172.20.0.1":              true,
		"fd12::1":                 true,
		"240e:30a:401:2000::abcd": true, // 同一路由器下的 IPv6，前缀相同
		"203.0.113.9":             true, // 与本机网卡同网段的公网 IPv4
		"240e:30a:401:2001::1":    false,
		"112.102.46.7":            false,
		"2001:db8::1":             false,
	} {
		if got := c.isLANLocked(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isLAN(%s) = %v, 期望 %v", addr, got, want)
		}
	}
}

func TestBetterPath(t *testing.T) {
	ms := time.Millisecond
	cases := []struct {
		name   string
		lanNew bool
		lat    time.Duration
		lanCur bool
		cur    time.Duration
		want   bool
	}{
		{"同类：快不到 20% 不换", false, 9 * ms, false, 10 * ms, false},
		{"同类：明显更快才换", false, 5 * ms, false, 10 * ms, true},
		{"同类：差不到 1ms 不换", true, 500 * time.Microsecond, true, 1200 * time.Microsecond, false},
		{"换到局域网：延迟相近", true, 17 * ms, false, 16 * ms, true},
		{"换到局域网：稍慢也换", true, 25 * ms, false, 16 * ms, true},
		{"换到局域网：慢太多不换", true, 40 * ms, false, 16 * ms, false},
		{"离开局域网：延迟相近不换", false, 15 * ms, true, 17 * ms, false},
		{"离开局域网：公网明显更快才换", false, 5 * ms, true, 30 * ms, true},
	}
	for _, c := range cases {
		if got := betterPath(c.lanNew, c.lat, c.lanCur, c.cur); got != c.want {
			t.Errorf("%s：betterPath = %v，期望 %v", c.name, got, c.want)
		}
	}
}

// 长时间没有流量时直连过期，应显示为空闲而不是中继；恢复通信后迟迟打不通才算中继。
func TestIdlePath(t *testing.T) {
	c := newTestConn(t, "127.0.0.1:0", []string{})
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddrPort("192.168.2.15:41700")
	c.SetPeers([]protocol.Node{{NodeKey: k.Public(), Name: "w", Online: true, Endpoints: []netip.AddrPort{addr}}})

	now := time.Now()
	c.mu.Lock()
	p := c.peers[k.Public()]
	p.best, p.bestLatency, p.bestUntil = addr, 3*time.Millisecond, now.Add(-time.Second)
	p.lastSend = now.Add(-time.Minute)
	c.mu.Unlock()

	c.tick(now)
	st := c.PeerStatus()[0]
	if !st.Direct || !st.Idle || !st.LAN || st.Addr != addr {
		t.Fatalf("空闲后状态 = %+v，期望 空闲的局域网直连", st)
	}

	// 对端上报的地址列表变了（不再包含空闲前的地址）：仍记得上次的直连
	c.SetPeers([]protocol.Node{{NodeKey: k.Public(), Name: "w", Online: true, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("203.0.113.7:9999")}}})
	if st := c.PeerStatus()[0]; !st.Direct || !st.Idle || st.Addr != addr {
		t.Fatalf("对端地址变化后状态 = %+v，期望 仍是空闲的局域网直连 %v", st, addr)
	}

	// 恢复通信超过探测超时仍未打通：改为中继
	c.mu.Lock()
	p.resumeAt = now.Add(-pingTimeout - time.Second)
	p.lastSend = now.Add(-pingTimeout) // 恢复通信时发过包
	c.mu.Unlock()
	c.tick(now)
	if st := c.PeerStatus()[0]; st.Direct || st.Idle {
		t.Fatalf("恢复后打不通，状态 = %+v，期望 中继", st)
	}

	// 有流量时过期：是真的断开，不算空闲
	c.mu.Lock()
	p.best, p.bestUntil, p.lastSend = addr, now.Add(-time.Second), now
	c.mu.Unlock()
	c.tick(now)
	if st := c.PeerStatus()[0]; st.Direct || st.Idle {
		t.Fatalf("有流量时过期，状态 = %+v，期望 中继", st)
	}

	// 之后不再有流量：显示空闲（没有可记住的直连地址）
	c.mu.Lock()
	p.lastSend = now.Add(-time.Minute)
	c.mu.Unlock()
	if st := c.PeerStatus()[0]; st.Direct || !st.Idle || st.Addr.IsValid() {
		t.Fatalf("没有流量，状态 = %+v，期望 空闲", st)
	}
}

// 从没直连过、也没有流量的对端（刚启动、换网或休眠唤醒后）显示空闲；正在经中继收发时才算中继。
func TestIdleWithoutPath(t *testing.T) {
	c := newTestConn(t, "127.0.0.1:0", []string{})
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	c.SetPeers([]protocol.Node{{NodeKey: k.Public(), Name: "w", Online: true}})
	if st := c.PeerStatus()[0]; st.Direct || !st.Idle {
		t.Fatalf("还没通信过，状态 = %+v，期望 空闲", st)
	}

	// 只收不发（对端经中继发来数据）：中继
	c.noteRelayRecv(k.Public())
	if st := c.PeerStatus()[0]; st.Direct || st.Idle {
		t.Fatalf("经中继收到数据，状态 = %+v，期望 中继", st)
	}

	// 本机在发：中继
	c.relayRecv.Clear()
	c.mu.Lock()
	c.peers[k.Public()].lastSend = time.Now()
	c.mu.Unlock()
	if st := c.PeerStatus()[0]; st.Direct || st.Idle {
		t.Fatalf("本机在发数据，状态 = %+v，期望 中继", st)
	}

	// 换网后（ResetPaths）没有流量：空闲
	c.mu.Lock()
	c.peers[k.Public()].lastSend = time.Now().Add(-time.Minute)
	c.mu.Unlock()
	c.ResetPaths()
	if st := c.PeerStatus()[0]; st.Direct || !st.Idle {
		t.Fatalf("换网后没有流量，状态 = %+v，期望 空闲", st)
	}
}

// 宿主提供本机地址（Android 11 起不能枚举网卡）时，候选地址、同网段判断和网络变化指纹都用它。
func TestLocalAddrsHook(t *testing.T) {
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	addrs := []netip.Prefix{
		netip.MustParsePrefix("192.168.77.5/24"),
		netip.MustParsePrefix("240e:30a:401:2000::5/64"),
		netip.MustParsePrefix("fe80::1/64"),   // 链路本地：不作为候选
		netip.MustParsePrefix("10.88.0.3/16"), // 虚拟网段本身：不作为候选
	}
	c, err := New(Options{PrivateKey: k, ListenAddr: "[::]:0", DisableSTUN: true, DisablePortMap: true,
		ExcludePrefixes: []netip.Prefix{netip.MustParsePrefix("10.88.0.0/16")},
		LocalAddrs:      func() ([]netip.Prefix, error) { return addrs, nil }})
	if err != nil {
		t.Skipf("无法打开双栈套接字: %v", err)
	}
	defer c.Close()
	eps, lan := c.localAddrs()
	want := []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("192.168.77.5"), c.port), netip.AddrPortFrom(netip.MustParseAddr("240e:30a:401:2000::5"), c.port)}
	if len(eps) != 2 || eps[0] != want[0] || eps[1] != want[1] {
		t.Fatalf("候选地址 = %v，期望 %v", eps, want)
	}
	if len(lan) != 2 || lan[1] != netip.MustParsePrefix("240e:30a:401:2000::/64") {
		t.Fatalf("网段 = %v", lan)
	}
	fp := c.LocalFingerprint()
	addrs = addrs[:1]
	if c.LocalFingerprint() == fp {
		t.Fatal("地址变化后指纹应变化")
	}
	if c.physicalBypassInterface() != nil {
		t.Fatal("宿主提供地址时不应绑定物理网卡")
	}
}

func TestInterfaceAddrs(t *testing.T) {
	addrs, err := InterfaceAddrs(nil)
	if err != nil {
		t.Skip(err)
	}
	for _, a := range addrs {
		if !a.IsValid() || a.Addr().Is4In6() {
			t.Errorf("地址格式不对: %v", a)
		}
	}
}
