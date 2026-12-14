package client

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

func echoRequestPacket(src, dst netip.Addr, id, seq uint16, data []byte) []byte {
	// 借用 echoReply 构造格式，再把类型改成 Echo 请求、交换地址
	b := echoReply(echoRequest{src: dst, dst: src, id: id, seq: seq, data: data})
	b[20] = 8
	b[22], b[23] = 0, 0
	cs := ^uint16(checksum(b[20:], 0))
	b[22], b[23] = byte(cs>>8), byte(cs)
	return b
}

func TestEchoReply(t *testing.T) {
	src, dst := netip.MustParseAddr("10.88.0.2"), netip.MustParseAddr("192.168.1.5")
	pkt := echoRequestPacket(src, dst, 0x1234, 7, []byte("abcdefg"))
	req, ok := parseEchoRequest(pkt)
	if !ok || req.src != src || req.dst != dst || req.id != 0x1234 || req.seq != 7 || string(req.data) != "abcdefg" {
		t.Fatalf("解析 Echo 请求失败: %+v %v", req, ok)
	}
	rep := echoReply(req)
	if checksum(rep[:20], 0) != 0xffff || checksum(rep[20:], 0) != 0xffff {
		t.Fatal("回应包校验和错误")
	}
	if netip.AddrFrom4([4]byte(rep[12:16])) != dst || netip.AddrFrom4([4]byte(rep[16:20])) != src || rep[20] != 0 {
		t.Fatal("回应包地址或类型错误")
	}
	// 非 Echo（TCP 包）不当作 ping
	tcp := slices.Clone(pkt)
	tcp[9] = 6
	if _, ok := parseEchoRequest(tcp); ok {
		t.Fatal("TCP 包不应被当作 ping")
	}
}

func TestSubnetForwarderPing(t *testing.T) {
	f := newSubnetForwarder(1280, nil, t.Logf)
	defer f.close()
	alive := netip.MustParseAddr("192.168.1.5")
	f.ping = func(_ context.Context, dst netip.Addr, _, _ uint16, _ []byte) bool { return dst == alive }
	self := netip.MustParseAddr("10.88.0.1")
	peer := netip.MustParseAddr("10.88.0.2")
	f.setPrefixes([]netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}, self)

	if !f.handle(echoRequestPacket(peer, alive, 1, 1, []byte("x"))) {
		t.Fatal("转发网段内的 ping 应被接管")
	}
	select {
	case rep := <-f.out:
		if netip.AddrFrom4([4]byte(rep[12:16])) != alive || rep[20] != 0 {
			t.Fatal("回应不对")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到 ping 回应")
	}

	// 目标不在线：接管但不回应
	if !f.handle(echoRequestPacket(peer, netip.MustParseAddr("192.168.1.6"), 1, 2, nil)) {
		t.Fatal("转发网段内的 ping 应被接管")
	}
	select {
	case <-f.out:
		t.Fatal("目标不在线时不应回应")
	case <-time.After(200 * time.Millisecond):
	}

	// 不在转发网段内、或发给本机虚拟 IP 的包不接管
	for _, dst := range []string{"192.168.2.5", "10.88.0.1"} {
		if f.handle(echoRequestPacket(peer, netip.MustParseAddr(dst), 1, 3, nil)) {
			t.Fatalf("发往 %s 的包不应被接管", dst)
		}
	}
	f.setPrefixes(nil, self)
	if f.active() || f.handle(echoRequestPacket(peer, alive, 1, 4, nil)) {
		t.Fatal("停止转发后不应接管")
	}
}

func TestAcceptRoutes(t *testing.T) {
	mk := func() key.Public {
		k, _ := key.NewPrivate()
		return k.Public()
	}
	r1, r2, r3, r4 := netip.MustParsePrefix("172.20.1.0/24"), netip.MustParsePrefix("172.20.2.0/24"),
		netip.MustParsePrefix("172.20.3.0/24"), netip.MustParsePrefix("172.20.4.0/24")
	a, b, c, d := mk(), mk(), mk(), mk()
	nm := &protocol.NetMap{
		Prefix: netip.MustParsePrefix("10.88.0.0/16"),
		Self:   protocol.Node{IP: netip.MustParseAddr("10.88.0.1"), Routes: []netip.Prefix{r4}},
		Peers: []protocol.Node{
			{NodeKey: b, IP: netip.MustParseAddr("10.88.0.3"), Online: true, Routes: []netip.Prefix{r1}},
			{NodeKey: a, IP: netip.MustParseAddr("10.88.0.2"), Online: true, Routes: []netip.Prefix{r1, r2}},
			{NodeKey: c, IP: netip.MustParseAddr("10.88.0.4"), Online: false, Routes: []netip.Prefix{r3}},
			{NodeKey: d, IP: netip.MustParseAddr("10.88.0.5"), Online: true, Routes: []netip.Prefix{r4}},
		},
	}
	// 本机所在的局域网（如果有）也作为一个对端转发的网段，应被跳过
	local := localPrefixes("", nil)
	var lanRoute netip.Prefix
	for _, p := range local {
		if protocol.CheckRoute(p, nm.Prefix) == nil {
			lanRoute = p
			nm.Peers[3].Routes = append(nm.Peers[3].Routes, p)
			break
		}
	}

	e := &engine{opts: &Options{}}
	e.prefs.accept = true
	got, notes := e.acceptRoutes(nm)
	if !slices.Equal(got[a], []netip.Prefix{r1, r2}) {
		t.Fatalf("a 应负责 r1、r2（虚拟 IP 更小）: %v", got[a])
	}
	if len(got[b]) != 0 || notes[r1] != "已经由另一台设备转发" {
		t.Fatalf("r1 已由 a 负责，b 不应再用，并说明原因: %v %q", got[b], notes[r1])
	}
	if !slices.Equal(got[c], []netip.Prefix{r3}) {
		t.Fatalf("离线设备转发的网段在没有其他选择时仍使用: %v", got[c])
	}
	if slices.Contains(got[d], r4) || notes[r4] == "" {
		t.Fatalf("本机自己转发的网段不应经其他设备访问: %v %q", got[d], notes[r4])
	}
	if lanRoute.IsValid() {
		if slices.Contains(got[d], lanRoute) || notes[lanRoute] == "" {
			t.Fatalf("本机局域网 %v 不应经虚拟网络访问: %v", lanRoute, got[d])
		}
	} else {
		t.Log("本机没有可用的局域网网段，跳过重叠检查")
	}

	e.prefs.accept = false
	got, notes = e.acceptRoutes(nm)
	if len(got) != 0 || notes[r1] == "" {
		t.Fatalf("不接受路由时不应使用任何网段: %v", got)
	}
}
