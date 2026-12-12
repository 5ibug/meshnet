// Package portmap 在家用路由器上为 P2P 的 UDP 端口申请端口映射，让对端可以从公网直接连进来。
// 依次尝试 PCP（RFC 6887）、NAT-PMP（RFC 6886）和 UPnP IGD；路由器不支持或关闭时静默放弃。
//
// 有了端口映射，即使本机在"对称型 NAT"后面（STUN 每次看到的端口都不同，打洞困难），
// 对端也能通过映射出的固定公网端口直接连接本机。
package portmap

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"
)

const leaseSeconds = 7200 // 映射有效期；到期前续期

// pmpPort 是 PCP / NAT-PMP 的端口（测试时改为本地端口）。
var pmpPort uint16 = 5351

// Mapping 是一个已建立的端口映射。
type Mapping struct {
	Protocol string         // "PCP"、"NAT-PMP" 或 "UPnP"
	External netip.AddrPort // 公网地址与端口
	Expires  time.Time

	lifetime time.Duration
	release  func(context.Context) error
}

func (m *Mapping) String() string {
	if m == nil {
		return ""
	}
	return fmt.Sprintf("%s %v", m.Protocol, m.External)
}

// Client 为一个本地 UDP 端口维护端口映射。
type Client struct {
	// Gateway 返回默认网关地址；为空时使用系统默认网关。
	Gateway func() (netip.Addr, error)
	// SSDPAddr 是 UPnP 发现请求的目标地址，默认 239.255.255.250:1900（测试时改为本地地址）。
	SSDPAddr string
	Logf     func(string, ...any)

	mu      sync.Mutex
	cur     *Mapping
	port    uint16
	lastTry time.Time
	failed  bool
}

func (c *Client) logf(f string, a ...any) {
	if c.Logf != nil {
		c.Logf(f, a...)
	}
}

// retryAfterFailure：所有协议都失败后，过一段时间才再试（网络变化时由 Invalidate 清除）。
const retryAfterFailure = 10 * time.Minute

// Map 返回本地端口 port 的有效映射；必要时新建或续期。没有可用映射时返回 nil。
func (c *Client) Map(ctx context.Context, port uint16) *Mapping {
	c.mu.Lock()
	cur := c.cur
	// 剩余有效期超过一半时直接复用，否则续期
	if cur != nil && c.port == port && time.Until(cur.Expires) > cur.lifetime/2 {
		c.mu.Unlock()
		return cur
	}
	if cur == nil && c.failed && time.Since(c.lastTry) < retryAfterFailure {
		c.mu.Unlock()
		return nil
	}
	c.lastTry = time.Now()
	c.mu.Unlock()

	m := c.create(ctx, port)
	if m != nil {
		m.lifetime = time.Until(m.Expires)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.port = port
	c.failed = m == nil
	if m != nil && (c.cur == nil || c.cur.External != m.External || c.cur.Protocol != m.Protocol) {
		c.logf("端口映射已建立：%s（UDP %d）", m, port)
	}
	if m == nil && c.cur != nil {
		c.logf("端口映射失效：%s", c.cur)
	}
	c.cur = m
	return m
}

// Current 返回当前的映射（可能为 nil）。
func (c *Client) Current() *Mapping {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil && time.Now().After(c.cur.Expires) {
		return nil
	}
	return c.cur
}

// Invalidate 在网络变化后调用：丢弃旧映射，下次 Map 时重新申请。
func (c *Client) Invalidate() {
	c.mu.Lock()
	c.cur, c.failed = nil, false
	c.mu.Unlock()
}

// Close 删除路由器上的映射（尽力而为）。
func (c *Client) Close() {
	c.mu.Lock()
	m := c.cur
	c.cur = nil
	c.mu.Unlock()
	if m != nil && m.release != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		m.release(ctx)
	}
}

func (c *Client) create(ctx context.Context, port uint16) *Mapping {
	gwFn := c.Gateway
	if gwFn == nil {
		gwFn = DefaultGateway
	}
	gw, gwErr := gwFn()
	if gwErr == nil && gw.Is4() {
		local := localAddrFor(gw)
		if m, err := c.pcp(ctx, gw, local, port); err == nil {
			return m
		}
		if m, err := c.natpmp(ctx, gw, port); err == nil {
			return m
		}
	}
	m, err := c.upnp(ctx, port)
	if err == nil {
		return m
	}
	return nil
}

// usableExternal 判断映射出的地址是否真的是公网地址（双重 NAT / 运营商级 NAT 时路由器拿到的是内网地址）。
func usableExternal(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsValid() && a.IsGlobalUnicast() && !a.IsPrivate() && !cgnat.Contains(a)
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// localAddrFor 返回访问网关时本机使用的地址。
func localAddrFor(gw netip.Addr) netip.Addr {
	c, err := net.Dial("udp4", netip.AddrPortFrom(gw, pmpPort).String())
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	ap, _ := netip.ParseAddrPort(c.LocalAddr().String())
	return ap.Addr().Unmap()
}

// exchange 向 addr 发送 UDP 请求并等待一个满足 ok 的响应，按 RFC 的退避重发。
func exchange(ctx context.Context, addr netip.AddrPort, req []byte, ok func([]byte) bool) ([]byte, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ua := net.UDPAddrFromAddrPort(addr)
	buf := make([]byte, 1500)
	wait := 250 * time.Millisecond
	for try := 0; try < 3; try++ {
		if _, err := conn.WriteToUDP(req, ua); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(wait)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		conn.SetReadDeadline(deadline)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				break // 超时，重发
			}
			if from.Addr().Unmap() == addr.Addr() && ok(buf[:n]) {
				return append([]byte(nil), buf[:n]...), nil
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wait *= 2
	}
	return nil, errors.New("网关无响应")
}

// ---------- NAT-PMP ----------

func (c *Client) natpmp(ctx context.Context, gw netip.Addr, port uint16) (*Mapping, error) {
	addr := netip.AddrPortFrom(gw, pmpPort)
	// 公网地址
	resp, err := exchange(ctx, addr, []byte{0, 0}, func(b []byte) bool { return len(b) >= 12 && b[1] == 128 })
	if err != nil {
		return nil, err
	}
	if code := binary.BigEndian.Uint16(resp[2:4]); code != 0 {
		return nil, fmt.Errorf("NAT-PMP 错误 %d", code)
	}
	ext := netip.AddrFrom4([4]byte(resp[8:12]))
	if !usableExternal(ext) {
		return nil, fmt.Errorf("NAT-PMP 公网地址 %v 不是公网地址", ext)
	}
	m, err := c.natpmpMap(ctx, addr, port, port, leaseSeconds)
	if err != nil {
		return nil, err
	}
	m.External = netip.AddrPortFrom(ext, m.External.Port())
	return m, nil
}

func (c *Client) natpmpMap(ctx context.Context, addr netip.AddrPort, port, wantExt uint16, lease uint32) (*Mapping, error) {
	req := make([]byte, 12)
	req[1] = 1 // UDP 映射
	binary.BigEndian.PutUint16(req[4:], port)
	binary.BigEndian.PutUint16(req[6:], wantExt)
	binary.BigEndian.PutUint32(req[8:], lease)
	resp, err := exchange(ctx, addr, req, func(b []byte) bool {
		return len(b) >= 16 && b[1] == 129 && binary.BigEndian.Uint16(b[8:10]) == port
	})
	if err != nil {
		return nil, err
	}
	if code := binary.BigEndian.Uint16(resp[2:4]); code != 0 {
		return nil, fmt.Errorf("NAT-PMP 映射错误 %d", code)
	}
	extPort := binary.BigEndian.Uint16(resp[10:12])
	got := binary.BigEndian.Uint32(resp[12:16])
	return &Mapping{
		Protocol: "NAT-PMP",
		External: netip.AddrPortFrom(netip.Addr{}, extPort),
		Expires:  time.Now().Add(time.Duration(got) * time.Second),
		release: func(ctx context.Context) error {
			_, err := c.natpmpMap(ctx, addr, port, 0, 0)
			return err
		},
	}, nil
}

// ---------- PCP ----------

func (c *Client) pcp(ctx context.Context, gw, local netip.Addr, port uint16) (*Mapping, error) {
	if !local.IsValid() {
		return nil, errors.New("无法确定本机地址")
	}
	var nonce [12]byte
	rand.Read(nonce[:])
	addr := netip.AddrPortFrom(gw, pmpPort)
	m, err := c.pcpMap(ctx, addr, local, nonce, port, leaseSeconds)
	if err != nil {
		return nil, err
	}
	if !usableExternal(m.External.Addr()) {
		return nil, fmt.Errorf("PCP 公网地址 %v 不是公网地址", m.External.Addr())
	}
	return m, nil
}

func (c *Client) pcpMap(ctx context.Context, addr netip.AddrPort, local netip.Addr, nonce [12]byte, port uint16, lease uint32) (*Mapping, error) {
	req := make([]byte, 60)
	req[0] = 2 // 版本
	req[1] = 1 // MAP 请求
	binary.BigEndian.PutUint32(req[4:], lease)
	l16 := local.As16()
	copy(req[8:24], l16[:])
	copy(req[24:36], nonce[:])
	req[36] = 17 // UDP
	binary.BigEndian.PutUint16(req[40:], port)
	binary.BigEndian.PutUint16(req[42:], port) // 希望的外部端口
	// 希望的外部地址：全零（IPv4 映射形式 ::ffff:0.0.0.0）
	req[54], req[55] = 0xff, 0xff
	resp, err := exchange(ctx, addr, req, func(b []byte) bool {
		// 只支持 NAT-PMP 的网关会立即回复版本 0 的"不支持的版本"
		return len(b) >= 4 && b[0] == 0 ||
			len(b) >= 60 && b[0] == 2 && b[1] == 0x81 && string(b[24:36]) == string(nonce[:])
	})
	if err != nil {
		return nil, err
	}
	if resp[0] != 2 {
		return nil, errors.New("网关不支持 PCP")
	}
	if code := resp[3]; code != 0 {
		return nil, fmt.Errorf("PCP 错误 %d", code)
	}
	got := binary.BigEndian.Uint32(resp[4:8])
	extPort := binary.BigEndian.Uint16(resp[42:44])
	ext := netip.AddrFrom16([16]byte(resp[44:60])).Unmap()
	return &Mapping{
		Protocol: "PCP",
		External: netip.AddrPortFrom(ext, extPort),
		Expires:  time.Now().Add(time.Duration(got) * time.Second),
		release: func(ctx context.Context) error {
			_, err := c.pcpMap(ctx, addr, local, nonce, port, 0)
			return err
		},
	}, nil
}
