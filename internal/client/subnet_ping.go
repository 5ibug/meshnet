package client

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// systemPing 真实地 ping 局域网设备，收到对应的回应时返回 true。
//
// 后台服务以 root / 管理员身份运行，优先使用原始 ICMP 套接字（三个系统都支持）；
// 不可用时退回无特权的 ICMP（macOS、以及允许 ping_group_range 的 Linux），此时系统会改写 ID，只按序号和数据匹配。
func systemPing(ctx context.Context, dst netip.Addr, id, seq uint16, data []byte) bool {
	network, privileged := "ip4:icmp", true
	c, err := icmp.ListenPacket(network, "0.0.0.0")
	if err != nil {
		network, privileged = "udp4", false
		if c, err = icmp.ListenPacket(network, "0.0.0.0"); err != nil {
			return false
		}
	}
	defer c.Close()
	msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: int(id), Seq: int(seq), Data: data}}
	b, err := msg.Marshal(nil)
	if err != nil {
		return false
	}
	var to net.Addr = &net.IPAddr{IP: dst.AsSlice()}
	if !privileged {
		to = &net.UDPAddr{IP: dst.AsSlice()}
	}
	if _, err := c.WriteTo(b, to); err != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(subnetPingTimeout)
	}
	c.SetReadDeadline(deadline)
	buf := make([]byte, 1500)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return false
		}
		var src net.IP
		switch a := from.(type) {
		case *net.IPAddr:
			src = a.IP
		case *net.UDPAddr:
			src = a.IP
		}
		if !src.Equal(dst.AsSlice()) {
			continue
		}
		m, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		e, ok := m.Body.(*icmp.Echo)
		if !ok || e.Seq != int(seq) || !bytes.Equal(e.Data, data) || (privileged && e.ID != int(id)) {
			continue
		}
		return true
	}
}
