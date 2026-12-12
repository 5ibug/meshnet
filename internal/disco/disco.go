// Package disco 实现 P2P 路径探测消息（Ping / Pong / CallMeMaybe）。
//
// 这些消息与 WireGuard 包、STUN 包共用同一个 UDP 端口，也可以经中继发送。
// 包格式：
//
//	[6 字节魔数][32 字节发送方公钥][24 字节随机数][密文]
//
// 密文用 XChaCha20-Poly1305 加密，密钥由双方设备密钥经 X25519 协商得到，
// 因此只有同网络中的对端才能构造有效消息，中间人无法伪造 Pong 把流量引走。
package disco

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/netip"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"

	"github.com/5ibug/meshnet/internal/key"
)

// Magic 是 disco 包的前缀。首字节 0xff 与 WireGuard（1..4）和 STUN（高两位为 0）都不冲突。
const Magic = "\xffMSHD\x01"

const (
	headerLen = len(Magic) + 32 + chacha20poly1305.NonceSizeX
	TxIDLen   = 12
	addrLen   = 18
	// MaxEndpoints 是一条 CallMeMaybe 最多携带的地址数。
	MaxEndpoints = 32
)

type MsgType byte

const (
	TypePing        MsgType = 1
	TypePong        MsgType = 2
	TypeCallMeMaybe MsgType = 3
)

// Message 是解密后的 disco 消息。
type Message struct {
	Type MsgType
	TxID [TxIDLen]byte
	// Src（仅 Pong）：应答方看到的 Ping 来源地址，也就是发起方在对方眼中的公网地址。
	Src netip.AddrPort
	// Endpoints（仅 CallMeMaybe）：发送方的候选地址，请接收方立即向这些地址发 Ping。
	Endpoints []netip.AddrPort
}

// Is 判断一个 UDP / 中继负载是否为 disco 包。
func Is(b []byte) bool { return len(b) >= headerLen && string(b[:len(Magic)]) == Magic }

// Sender 返回包中声明的发送方公钥（未经验证，需用 Open 解密确认）。
func Sender(b []byte) (k key.Public, ok bool) {
	if !Is(b) {
		return k, false
	}
	copy(k[:], b[len(Magic):len(Magic)+32])
	return k, true
}

// SharedKey 计算与某个对端之间的 disco 加密密钥。
func SharedKey(priv key.Private, peer key.Public) ([32]byte, error) {
	var out [32]byte
	s, err := curve25519.X25519(priv[:], peer[:])
	if err != nil {
		return out, err
	}
	h := sha256.New()
	h.Write([]byte("meshnet disco v1"))
	h.Write(s)
	copy(out[:], h.Sum(nil))
	return out, nil
}

// NewTxID 生成随机事务 ID。
func NewTxID() (t [TxIDLen]byte) {
	rand.Read(t[:])
	return t
}

// Seal 加密并封装一条消息。
func Seal(shared *[32]byte, self key.Public, m *Message) []byte {
	pt := []byte{byte(m.Type), 0}
	switch m.Type {
	case TypePing:
		pt = append(pt, m.TxID[:]...)
	case TypePong:
		pt = append(pt, m.TxID[:]...)
		pt = appendAddr(pt, m.Src)
	case TypeCallMeMaybe:
		for i, ep := range m.Endpoints {
			if i == MaxEndpoints {
				break
			}
			pt = appendAddr(pt, ep)
		}
	}
	aead, _ := chacha20poly1305.NewX(shared[:])
	out := make([]byte, headerLen, headerLen+len(pt)+aead.Overhead())
	copy(out, Magic)
	copy(out[len(Magic):], self[:])
	rand.Read(out[len(Magic)+32 : headerLen])
	return aead.Seal(out, out[len(Magic)+32:headerLen], pt, out[:len(Magic)+32])
}

var errBad = errors.New("disco: 无效消息")

// Open 解密并解析一条消息。
func Open(shared *[32]byte, b []byte) (*Message, error) {
	if !Is(b) {
		return nil, errBad
	}
	aead, _ := chacha20poly1305.NewX(shared[:])
	pt, err := aead.Open(nil, b[len(Magic)+32:headerLen], b[headerLen:], b[:len(Magic)+32])
	if err != nil || len(pt) < 2 {
		return nil, errBad
	}
	m := &Message{Type: MsgType(pt[0])}
	body := pt[2:] // pt[1] 保留给以后的版本号
	switch m.Type {
	case TypePing:
		if len(body) < TxIDLen {
			return nil, errBad
		}
		copy(m.TxID[:], body)
	case TypePong:
		if len(body) < TxIDLen+addrLen {
			return nil, errBad
		}
		copy(m.TxID[:], body)
		m.Src = parseAddr(body[TxIDLen:])
	case TypeCallMeMaybe:
		for len(body) >= addrLen && len(m.Endpoints) < MaxEndpoints {
			if ep := parseAddr(body); ep.IsValid() {
				m.Endpoints = append(m.Endpoints, ep)
			}
			body = body[addrLen:]
		}
	default:
		return nil, errBad
	}
	return m, nil
}

func appendAddr(b []byte, ap netip.AddrPort) []byte {
	a := ap.Addr().As16()
	b = append(b, a[:]...)
	return binary.BigEndian.AppendUint16(b, ap.Port())
}

func parseAddr(b []byte) netip.AddrPort {
	a := netip.AddrFrom16([16]byte(b[:16])).Unmap()
	p := binary.BigEndian.Uint16(b[16:18])
	if !a.IsValid() || a.IsUnspecified() || p == 0 {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(a, p)
}
