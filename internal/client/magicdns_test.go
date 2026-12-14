package client

import (
	"encoding/binary"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/5ibug/meshnet/internal/protocol"
)

func dnsQuery(t *testing.T, m *magicDNS, name string, typ dnsmessage.Type) (dnsmessage.RCode, []dnsmessage.Resource) {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 77, RecursionDesired: true})
	b.StartQuestions()
	b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET})
	q, _ := b.Finish()
	client := [4]byte{10, 88, 0, 1}
	pkt := buildUDP4(client, m.ip.As4(), 53000, 53, q)
	resp := m.handlePacket(pkt)
	if len(resp) < 28 {
		t.Fatalf("没有应答: %q", name)
	}
	// 校验 IP 与 UDP 校验和
	if checksum(resp[:20], 0) != 0xffff {
		t.Fatal("IP 校验和错误")
	}
	var ph [12]byte
	copy(ph[0:8], append(resp[12:16:16], resp[16:20]...))
	ph[9] = 17
	binary.BigEndian.PutUint16(ph[10:], uint16(len(resp)-20))
	if checksum(resp[20:], checksum(ph[:], 0)) != 0xffff {
		t.Fatal("UDP 校验和错误")
	}
	if netip.AddrFrom4([4]byte(resp[16:20])) != netip.AddrFrom4(client) || binary.BigEndian.Uint16(resp[22:24]) != 53000 {
		t.Fatal("应答地址不对")
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(resp[28:]); err != nil {
		t.Fatal(err)
	}
	if msg.ID != 77 {
		t.Fatal("ID 不一致")
	}
	return msg.RCode, msg.Answers
}

func TestMagicDNS(t *testing.T) {
	prefix := netip.MustParsePrefix("10.88.0.0/16")
	if ip := protocol.MagicDNSIP(prefix); ip.String() != "10.88.255.254" {
		t.Fatalf("MagicDNS 地址应为 10.88.255.254，实际 %v", ip)
	}
	m := newMagicDNS(prefix)
	m.update(&protocol.NetMap{
		Self:  protocol.Node{Name: "mac-mini", IP: netip.MustParseAddr("10.88.0.1")},
		Peers: []protocol.Node{{Name: "小明的-macbook", IP: netip.MustParseAddr("10.88.0.2")}},
	})
	rc, ans := dnsQuery(t, m, "Mac-Mini.mesh.", dnsmessage.TypeA)
	if rc != dnsmessage.RCodeSuccess || len(ans) != 1 || ans[0].Body.(*dnsmessage.AResource).A != [4]byte{10, 88, 0, 1} {
		t.Fatalf("A 记录异常: %v %v", rc, ans)
	}
	// 中文设备名以 punycode 查询
	puny := FQDN("小明的-macbook")
	rc, ans = dnsQuery(t, m, puny+".", dnsmessage.TypeA)
	if rc != dnsmessage.RCodeSuccess || len(ans) != 1 {
		t.Fatalf("中文设备名 %s 解析异常: %v %v", puny, rc, ans)
	}
	if rc, ans = dnsQuery(t, m, "mac-mini.mesh.", dnsmessage.TypeAAAA); rc != dnsmessage.RCodeSuccess || len(ans) != 0 {
		t.Fatalf("AAAA 应为空应答: %v %v", rc, ans)
	}
	if rc, _ = dnsQuery(t, m, "nope.mesh.", dnsmessage.TypeA); rc != dnsmessage.RCodeNameError {
		t.Fatalf("不存在的设备应返回 NXDOMAIN: %v", rc)
	}
	if rc, _ = dnsQuery(t, m, "example.com.", dnsmessage.TypeA); rc != dnsmessage.RCodeRefused {
		t.Fatalf("其他域名应返回 REFUSED: %v", rc)
	}
	// 发给其他地址的包不处理
	if m.handlePacket(buildUDP4([4]byte{10, 88, 0, 1}, [4]byte{10, 88, 0, 2}, 1, 53, []byte{1})) != nil {
		t.Fatal("不应处理发给其他地址的包")
	}
}

// 宿主提供上游 DNS 时，非 .mesh 查询转发给上游（无应答的上游跳过），应答写回虚拟网卡。
func TestMagicDNSForward(t *testing.T) {
	old := dnsUpstreamWait
	dnsUpstreamWait = 300 * time.Millisecond
	defer func() { dnsUpstreamWait = old }()

	// 不应答的上游
	dead, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	// 正常的上游：A 记录一律回 1.2.3.4
	up, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := up.ReadFrom(buf)
			if err != nil {
				return
			}
			var msg dnsmessage.Message
			if msg.Unpack(buf[:n]) != nil {
				continue
			}
			msg.Response = true
			msg.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: msg.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 30},
				Body: &dnsmessage.AResource{A: [4]byte{1, 2, 3, 4}}}}
			out, _ := msg.Pack()
			up.WriteTo(out, from)
		}
	}()

	m := newMagicDNS(netip.MustParsePrefix("10.88.0.0/16"))
	m.update(&protocol.NetMap{Self: protocol.Node{Name: "mac-mini", IP: netip.MustParseAddr("10.88.0.1")}})
	var protected atomic.Int32
	m.protect = func(fd int) error {
		if fd <= 0 {
			t.Errorf("protect 收到无效的 fd %d", fd)
		}
		protected.Add(1)
		return nil
	}
	upstreams := []netip.AddrPort{netip.MustParseAddrPort(dead.LocalAddr().String()), netip.MustParseAddrPort(up.LocalAddr().String())}
	m.upstream = func() []netip.AddrPort { return upstreams }
	sent := make(chan []byte, 4)
	m.send = func(pkt []byte) { sent <- pkt }

	query := func(name string) (dnsmessage.RCode, []dnsmessage.Resource) {
		t.Helper()
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 99, RecursionDesired: true})
		b.StartQuestions()
		b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		q, _ := b.Finish()
		if resp := m.handlePacket(buildUDP4([4]byte{10, 88, 0, 1}, m.ip.As4(), 40000, 53, q)); resp == nil || len(resp) != 0 {
			t.Fatalf("转发的查询应被截获且不立即应答: %v", resp)
		}
		var pkt []byte
		select {
		case pkt = <-sent:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s 没有收到转发的应答", name)
		}
		if netip.AddrFrom4([4]byte(pkt[12:16])) != m.ip || binary.BigEndian.Uint16(pkt[22:24]) != 40000 {
			t.Fatal("应答地址不对")
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(pkt[28:]); err != nil || msg.ID != 99 {
			t.Fatalf("应答异常: %v %v", err, msg.ID)
		}
		return msg.RCode, msg.Answers
	}
	rc, ans := query("example.com.")
	if rc != dnsmessage.RCodeSuccess || len(ans) != 1 || ans[0].Body.(*dnsmessage.AResource).A != [4]byte{1, 2, 3, 4} {
		t.Fatalf("转发结果异常: %v %v", rc, ans)
	}
	if protected.Load() < 2 {
		t.Fatalf("每个转发套接字都应调用 protect，实际 %d 次", protected.Load())
	}
	// .mesh 仍在本机应答
	if rc, ans := dnsQuery(t, m, "mac-mini.mesh.", dnsmessage.TypeA); rc != dnsmessage.RCodeSuccess || len(ans) != 1 {
		t.Fatalf(".mesh 应在本机应答: %v %v", rc, ans)
	}
	// 所有上游都不应答：SERVFAIL
	upstreams = upstreams[:1]
	if rc, _ := query("example.org."); rc != dnsmessage.RCodeServerFailure {
		t.Fatalf("上游都失败时应返回 SERVFAIL: %v", rc)
	}
}
