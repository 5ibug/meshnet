package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// 子网路由：nas 转发“家里的局域网”198.51.100.0/24（测试中映射到本机回环地址上的服务），
// 批准后 laptop 可以经 nas 访问局域网设备的 TCP、UDP 服务；停用后无法访问。
func TestSubnetRouter(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	// “局域网设备”上的服务：TCP 回显 + UDP 回显，监听在本机回环地址
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			udpConn.WriteTo(append([]byte("echo:"), buf[:n]...), from)
		}
	}()

	lan := netip.MustParsePrefix("198.51.100.0/24")
	lanHost := netip.MustParseAddr("198.51.100.10")
	var dialed atomic.Int32
	// nas 连接“局域网设备”时，把 198.51.100.10 换成本机回环地址上的服务
	subnetDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil || ap.Addr() != lanHost {
			return nil, fmt.Errorf("测试中只有 %v 可达，拒绝连接 %s", lanHost, addr)
		}
		dialed.Add(1)
		var d net.Dialer
		switch {
		case strings.HasPrefix(network, "tcp"):
			return d.DialContext(ctx, network, tcpLn.Addr().String())
		default:
			return d.DialContext(ctx, network, udpConn.LocalAddr().String())
		}
	}

	srv := newControl(t, logf, "frank", "frankpass")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	nas := newNode(t, ts.URL, "frank", "frankpass", "nas", logf)
	nas.opts.SubnetDial = subnetDial
	// 先登录，再在状态文件里写入要转发的网段（相当于 meshnet set --advertise-routes）
	st, err := client.EnsureLogin(context.Background(), &nas.opts)
	if err != nil {
		t.Fatal(err)
	}
	st.AdvertiseRoutes = []netip.Prefix{lan}
	if err := st.Save(nas.opts.StatePath); err != nil {
		t.Fatal(err)
	}
	laptop := newNode(t, ts.URL, "frank", "frankpass", "laptop", logf)
	nas.start()
	laptop.start()
	defer nas.stop()
	defer laptop.stop()

	laptop.waitFor("nas 上线", peerOnline("nas"))
	nas.waitFor("laptop 上线", peerOnline("laptop"))

	tcpDst := netip.AddrPortFrom(lanHost, 8080)
	udpDst := netip.AddrPortFrom(lanHost, 5353)
	tryTCP := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c, err := laptop.netstack().DialContextTCPAddrPort(ctx, tcpDst)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		msg := []byte("hello lan")
		if _, err := c.Write(msg); err != nil {
			return err
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			return err
		}
		if string(got) != string(msg) {
			return fmt.Errorf("回显不对: %q", got)
		}
		return nil
	}

	// 1. 未批准：laptop 不知道这个网段，连接失败；nas 也不会去连局域网设备
	if err := tryTCP(); err == nil {
		t.Fatal("未批准时不应能访问局域网")
	}
	if dialed.Load() != 0 {
		t.Fatal("未批准时 nas 不应转发")
	}

	// 2. 批准后：TCP、UDP 都能访问，大流量完整
	waitCond(t, "nas 上报转发申请", func() bool {
		return srv.SetApprovedRoutes("frank", "nas", []netip.Prefix{lan}) == nil
	})
	laptop.waitFor("网络地图中出现 nas 转发的网段", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "nas" && slices.Contains(p.Routes, lan) {
				return true
			}
		}
		return false
	})
	waitCond(t, "经 nas 访问局域网 TCP 服务", func() bool { return tryTCP() == nil })
	if d := roundTrip(t, laptop.netstack(), tcpDst, 1<<20); d > 0 {
		t.Logf("经子网路由回显 1MB 耗时 %v", d)
	}

	uc, err := laptop.netstack().DialUDPAddrPort(netip.AddrPort{}, udpDst)
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	waitCond(t, "经 nas 访问局域网 UDP 服务", func() bool {
		uc.Write([]byte("ping"))
		uc.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 64)
		n, err := uc.Read(buf)
		return err == nil && string(buf[:n]) == "echo:ping"
	})

	// 不在转发网段内的地址：nas 不处理
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if c, err := laptop.netstack().DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("203.0.113.1:80")); err == nil {
		c.Close()
		t.Fatal("不在转发网段内的地址不应能连通")
	}
	cancel()

	// 3. 停用后无法访问
	if err := srv.SetApprovedRoutes("frank", "nas", nil); err != nil {
		t.Fatal(err)
	}
	laptop.waitFor("nas 的网段被撤销", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "nas" && len(p.Routes) == 0 {
				return true
			}
		}
		return false
	})
	waitCond(t, "停用后无法访问", func() bool { return tryTCP() != nil })
}

func waitCond(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", desc)
}
