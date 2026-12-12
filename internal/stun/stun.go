// Package stun 实现最小的 STUN（RFC 5389）Binding 请求/响应，用来获知本机 UDP 端口在 NAT 外的公网地址。
package stun

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/netip"
)

const (
	magicCookie   = 0x2112A442
	headerLen     = 20
	bindingReq    = 0x0001
	bindingResp   = 0x0101
	attrMapped    = 0x0001
	attrXorMapped = 0x0020
)

type TxID [12]byte

// Request 构造一个 Binding 请求。
func Request() (TxID, []byte) {
	var t TxID
	rand.Read(t[:])
	b := make([]byte, headerLen)
	binary.BigEndian.PutUint16(b[0:], bindingReq)
	binary.BigEndian.PutUint32(b[4:], magicCookie)
	copy(b[8:], t[:])
	return t, b
}

// IsResponse 判断是否为 Binding 成功响应。
// 只认成功响应（类型 0x0101）：WireGuard 包第 2 字节总是 0，因此不可能被误判。
func IsResponse(b []byte) bool {
	return len(b) >= headerLen &&
		binary.BigEndian.Uint16(b[0:]) == bindingResp &&
		binary.BigEndian.Uint32(b[4:]) == magicCookie
}

var errBad = errors.New("stun: 无效响应")

// ParseResponse 解析 Binding 响应，返回事务 ID 与映射地址。
func ParseResponse(b []byte) (TxID, netip.AddrPort, error) {
	var t TxID
	if !IsResponse(b) {
		return t, netip.AddrPort{}, errBad
	}
	copy(t[:], b[8:20])
	n := int(binary.BigEndian.Uint16(b[2:]))
	attrs := b[headerLen:]
	if n < len(attrs) {
		attrs = attrs[:n]
	}
	var mapped netip.AddrPort
	for len(attrs) >= 4 {
		typ := binary.BigEndian.Uint16(attrs[0:])
		l := int(binary.BigEndian.Uint16(attrs[2:]))
		if 4+l > len(attrs) {
			break
		}
		v := attrs[4 : 4+l]
		switch typ {
		case attrXorMapped:
			if ap, ok := parseAddr(v, true, b[4:20]); ok {
				return t, ap, nil
			}
		case attrMapped:
			if ap, ok := parseAddr(v, false, nil); ok {
				mapped = ap
			}
		}
		attrs = attrs[4+(l+3)&^3:]
	}
	if mapped.IsValid() {
		return t, mapped, nil
	}
	return t, netip.AddrPort{}, errBad
}

func parseAddr(v []byte, xor bool, cookieAndTx []byte) (netip.AddrPort, bool) {
	if len(v) < 4 {
		return netip.AddrPort{}, false
	}
	port := binary.BigEndian.Uint16(v[2:])
	if xor {
		port ^= magicCookie >> 16
	}
	var ip []byte
	switch v[1] {
	case 1:
		if len(v) < 8 {
			return netip.AddrPort{}, false
		}
		ip = append([]byte(nil), v[4:8]...)
	case 2:
		if len(v) < 20 {
			return netip.AddrPort{}, false
		}
		ip = append([]byte(nil), v[4:20]...)
	default:
		return netip.AddrPort{}, false
	}
	if xor {
		for i := range ip {
			ip[i] ^= cookieAndTx[i]
		}
	}
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(a.Unmap(), port), true
}
