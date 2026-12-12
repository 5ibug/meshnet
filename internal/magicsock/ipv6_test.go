package magicsock

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/stun"
)

// fakeSTUN 在 addr 上回答 STUN 请求，总是告诉对方它的地址是 mapped。
func fakeSTUN(t *testing.T, addr string, mapped netip.AddrPort) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Skipf("无法监听 %s（本机可能没有 IPv6）: %v", addr, err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, src, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := stun.Response(buf[:n], mapped); resp != nil {
				pc.WriteTo(resp, src)
			}
		}
	}()
	return pc.LocalAddr().String()
}

func newTestConn(t *testing.T, listen string, stunServers []string) *Conn {
	t.Helper()
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{PrivateKey: k, ListenAddr: listen, STUNServers: stunServers, DisablePortMap: true})
	if err != nil {
		t.Skipf("无法打开 %s: %v", listen, err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestSTUNDualStack(t *testing.T) {
	m4 := netip.MustParseAddrPort("203.0.113.5:40001")
	m6 := netip.MustParseAddrPort("[2001:db8::5]:40001")
	s4 := fakeSTUN(t, "127.0.0.1:0", m4)
	s6 := fakeSTUN(t, "[::1]:0", m6)

	// 双栈套接字：IPv4、IPv6 的 STUN 都能问到
	c := newTestConn(t, "[::]:0", []string{s4, s6})
	c.UpdateEndpoints(context.Background())
	eps := c.Endpoints()
	if !slices.Contains(eps, m4) || !slices.Contains(eps, m6) {
		t.Fatalf("候选地址应包含 IPv4 与 IPv6 的 STUN 结果: %v", eps)
	}
	if !c.IPv6() {
		t.Fatal("IPv6 STUN 成功时 IPv6() 应为 true")
	}
	if c.NAT() != "" {
		t.Fatalf("只有一个 IPv4 结果时 NAT 类型应为未知，实际 %q", c.NAT())
	}

	// 只有 IPv4 STUN：IPv6 不可用
	c2 := newTestConn(t, "[::]:0", []string{s4})
	c2.UpdateEndpoints(context.Background())
	if c2.IPv6() {
		t.Fatal("没有 IPv6 STUN 结果时 IPv6() 应为 false")
	}
	if eps := c2.Endpoints(); !slices.Contains(eps, m4) {
		t.Fatalf("候选地址缺少 IPv4 STUN 结果: %v", eps)
	}
}

func TestExcludesULA(t *testing.T) {
	c := newTestConn(t, "127.0.0.1:0", []string{})
	for _, s := range []string{"fdfe:dcba:9876::1", "fd00::1", "198.18.0.1"} {
		if c.usableAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s 不应作为候选地址", s)
		}
	}
	for _, s := range []string{"240e:30a:401:2000::1", "2001:db8::1", "203.0.113.1", "::1"} {
		if !c.usableAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s 应可作为候选地址", s)
		}
	}
}
