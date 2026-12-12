// Package key 定义设备使用的 Curve25519 密钥（同时也是 WireGuard 密钥）。
package key

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"golang.org/x/crypto/curve25519"
)

// Private 是设备私钥，永远不离开本机。
type Private [32]byte

// Public 是设备公钥，同时作为设备在网络中的身份标识。
type Public [32]byte

// NewPrivate 生成一个新的 WireGuard 私钥。
func NewPrivate() (Private, error) {
	var k Private
	if _, err := rand.Read(k[:]); err != nil {
		return k, err
	}
	// Curve25519 clamping
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	return k, nil
}

func (k Private) IsZero() bool { return k == Private{} }

func (k Private) Public() Public {
	var p Public
	out, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err != nil {
		panic(err)
	}
	copy(p[:], out)
	return p
}

// Hex 用于 wireguard-go 的 UAPI 配置。
func (k Private) Hex() string { return hex.EncodeToString(k[:]) }

func (k Private) MarshalText() ([]byte, error) {
	return []byte(base64.StdEncoding.EncodeToString(k[:])), nil
}

func (k *Private) UnmarshalText(b []byte) error { return decodeB64(k[:], string(b)) }

func (p Public) IsZero() bool { return p == Public{} }

func (p Public) String() string { return base64.StdEncoding.EncodeToString(p[:]) }

// ShortString 用于日志显示。
func (p Public) ShortString() string { return "[" + p.String()[:8] + "]" }

func (p Public) Hex() string { return hex.EncodeToString(p[:]) }

func (p Public) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

func (p *Public) UnmarshalText(b []byte) error { return decodeB64(p[:], string(b)) }

// ParsePublic 解析 base64 编码的公钥。
func ParsePublic(s string) (Public, error) {
	var p Public
	err := decodeB64(p[:], s)
	return p, err
}

// ParsePublicHex 解析十六进制编码的公钥（wireguard-go 的 endpoint 字符串使用此格式）。
func ParsePublicHex(s string) (Public, error) {
	var p Public
	b, err := hex.DecodeString(s)
	if err != nil {
		return p, err
	}
	if len(b) != 32 {
		return p, fmt.Errorf("公钥长度错误: %d", len(b))
	}
	copy(p[:], b)
	return p, nil
}

func decodeB64(dst []byte, s string) error {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	if len(b) != len(dst) {
		return fmt.Errorf("密钥长度错误: %d", len(b))
	}
	copy(dst, b)
	return nil
}
