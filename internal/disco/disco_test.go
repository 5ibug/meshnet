package disco

import (
	"net/netip"
	"testing"

	"github.com/5ibug/meshnet/internal/key"
)

func TestSealOpen(t *testing.T) {
	a, _ := key.NewPrivate()
	b, _ := key.NewPrivate()
	c, _ := key.NewPrivate()
	ab, _ := SharedKey(a, b.Public())
	ba, _ := SharedKey(b, a.Public())
	if ab != ba {
		t.Fatal("双方协商出的密钥不一致")
	}
	src := netip.MustParseAddrPort("203.0.113.7:41700")
	tx := NewTxID()
	pkt := Seal(&ab, a.Public(), &Message{Type: TypePong, TxID: tx, Src: src})
	if !Is(pkt) {
		t.Fatal("Is 未识别 disco 包")
	}
	if s, _ := Sender(pkt); s != a.Public() {
		t.Fatal("发送方公钥错误")
	}
	m, err := Open(&ba, pkt)
	if err != nil || m.Type != TypePong || m.TxID != tx || m.Src != src {
		t.Fatalf("解析失败: %+v %v", m, err)
	}

	// 第三方无法解密；篡改任何字节都会失败
	cb, _ := SharedKey(c, b.Public())
	if _, err := Open(&cb, pkt); err == nil {
		t.Fatal("第三方竟能解密")
	}
	for _, i := range []int{3, 10, len(pkt) - 1} {
		bad := append([]byte(nil), pkt...)
		bad[i] ^= 1
		if _, err := Open(&ba, bad); err == nil {
			t.Fatalf("篡改第 %d 字节后仍能解密", i)
		}
	}

	eps := []netip.AddrPort{
		netip.MustParseAddrPort("192.168.1.5:41700"),
		netip.MustParseAddrPort("[2001:db8::1]:41700"),
	}
	m, err = Open(&ba, Seal(&ab, a.Public(), &Message{Type: TypeCallMeMaybe, Endpoints: eps}))
	if err != nil || len(m.Endpoints) != 2 || m.Endpoints[0] != eps[0] || m.Endpoints[1] != eps[1] {
		t.Fatalf("CallMeMaybe 解析失败: %+v %v", m, err)
	}

	// WireGuard 包与 STUN 包不会被误判
	for _, b := range [][]byte{{1, 0, 0, 0}, {4, 0, 0, 0, 1, 2}, {0, 1, 0, 0, 0x21, 0x12, 0xa4, 0x42}} {
		if Is(append(b, make([]byte, 100)...)) {
			t.Fatalf("误判: %x", b)
		}
	}
}
