package client

import (
	"encoding/binary"
	"net/netip"
	"testing"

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
