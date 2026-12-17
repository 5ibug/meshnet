package stun

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestParseResponse(t *testing.T) {
	tx, req := Request()
	if len(req) != 20 || IsResponse(req) {
		t.Fatal("请求格式错误")
	}
	want := netip.MustParseAddrPort("203.0.113.9:54321")

	// 构造带 XOR-MAPPED-ADDRESS 的响应
	resp := make([]byte, 20, 32)
	binary.BigEndian.PutUint16(resp[0:], bindingResp)
	binary.BigEndian.PutUint16(resp[2:], 12)
	binary.BigEndian.PutUint32(resp[4:], magicCookie)
	copy(resp[8:], tx[:])
	attr := make([]byte, 12)
	binary.BigEndian.PutUint16(attr[0:], attrXorMapped)
	binary.BigEndian.PutUint16(attr[2:], 8)
	attr[5] = 1
	binary.BigEndian.PutUint16(attr[6:], want.Port()^uint16(magicCookie>>16))
	ip := want.Addr().As4()
	for i := range ip {
		attr[8+i] = ip[i] ^ resp[4+i]
	}
	resp = append(resp, attr...)

	if !IsResponse(resp) {
		t.Fatal("未识别响应")
	}
	gotTx, got, err := ParseResponse(resp)
	if err != nil || gotTx != tx || got != want {
		t.Fatalf("got %v %v, want %v", got, err, want)
	}

	// WireGuard 数据包（类型 4，第 2 字节为 0）即使恰好带有魔数也不会被误判
	wg := append([]byte(nil), resp...)
	wg[0], wg[1] = 4, 0
	if IsResponse(wg) {
		t.Fatal("WireGuard 包被误判为 STUN")
	}
}

func TestResponseRoundTrip(t *testing.T) {
	for _, s := range []string{"203.0.113.9:54321", "[2001:db8::1234]:41700"} {
		want := netip.MustParseAddrPort(s)
		tx, req := Request()
		if !IsRequest(req) {
			t.Fatal("未识别请求")
		}
		resp := Response(req, want)
		gotTx, got, err := ParseResponse(resp)
		if err != nil || gotTx != tx || got != want {
			t.Fatalf("%s: got %v %v", s, got, err)
		}
	}
	if Response([]byte("not stun"), netip.MustParseAddrPort("1.2.3.4:5")) != nil {
		t.Fatal("非请求应返回 nil")
	}
}

// 最后一个属性长度不是 4 的倍数、又省略了填充时，解析不能越界（以前会 panic）。
func TestParseResponseUnpaddedAttr(t *testing.T) {
	b := make([]byte, 25)
	binary.BigEndian.PutUint16(b[0:], bindingResp)
	binary.BigEndian.PutUint16(b[2:], 5)
	binary.BigEndian.PutUint32(b[4:], magicCookie)
	binary.BigEndian.PutUint16(b[20:], 0x8022) // SOFTWARE
	binary.BigEndian.PutUint16(b[22:], 1)
	if _, _, err := ParseResponse(b); err == nil {
		t.Fatal("没有映射地址的响应应当报错")
	}
}

func FuzzParseResponse(f *testing.F) {
	_, req := Request()
	f.Add(Response(req, netip.MustParseAddrPort("203.0.113.9:1")))
	f.Add(Response(req, netip.MustParseAddrPort("[2001:db8::1]:2")))
	f.Fuzz(func(t *testing.T, b []byte) {
		ParseResponse(b)
	})
}
