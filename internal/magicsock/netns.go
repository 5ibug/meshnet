package magicsock

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// 很多代理软件的 TUN 模式会接管默认路由，并对 DNS 返回 198.18.x.x 的 fake-ip。
// 这时 P2P 的 UDP 包会被代理软件转发（源端口被改写），打洞必然失败。
// 处理办法：检测到默认路由走的是 TUN 网卡时，把 P2P 套接字绑定到物理网卡，
// 并经该网卡直接向公共 DNS 查询 STUN 服务器的真实地址。

// 公共 DNS（仅在检测到代理接管时使用）。
var bypassDNSServers = []string{"223.5.5.5:53", "119.29.29.29:53"}

// physicalBypassInterface 返回需要绑定的物理网卡；默认路由正常（不经 TUN）时返回 nil。
func (c *Conn) physicalBypassInterface() *net.Interface {
	if !supportsBypass || c.opts.LocalAddrs != nil {
		return nil // 宿主提供网卡地址时（Android）由宿主负责让本程序的流量不进 VPN
	}
	// 向公网地址"连接" UDP 不会发出任何包，只用来查询路由选中的源地址
	probe, err := net.Dial("udp4", "223.5.5.5:53")
	if err != nil {
		return nil
	}
	src, _ := netip.ParseAddrPort(probe.LocalAddr().String())
	probe.Close()
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	routeIfc := ""
	for _, ifc := range ifs {
		if addrs, _ := ifc.Addrs(); slices.ContainsFunc(addrs, func(a net.Addr) bool {
			ipn, ok := a.(*net.IPNet)
			return ok && ipn.IP.Equal(src.Addr().AsSlice())
		}) {
			routeIfc = ifc.Name
		}
	}
	srcIP := src.Addr().Unmap()
	if c.usableAddr(srcIP) && !skipInterface(routeIfc) && !fakeIPRange.Contains(srcIP) {
		return nil // 默认路由走物理网卡，无需绑定
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			ifc.Flags&net.FlagBroadcast == 0 || skipInterface(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				if ip, ok := netip.AddrFromSlice(ipn.IP.To4()); ok && c.usableAddr(ip) && !ip.IsLinkLocalUnicast() && !fakeIPRange.Contains(ip) {
					return &ifc
				}
			}
		}
	}
	return nil
}

// applyBypass 按当前网络情况绑定/解绑物理网卡，返回用于 STUN 域名解析的 Resolver。
func (c *Conn) applyBypass() *net.Resolver {
	ifc := c.physicalBypassInterface()
	idx, name := 0, ""
	if ifc != nil {
		idx, name = ifc.Index, ifc.Name
	}
	c.mu.Lock()
	prev := c.boundIf
	c.boundIf = idx
	c.mu.Unlock()
	if idx != prev {
		if err := bindUDPConn(c.pconn, idx); err != nil && idx != 0 {
			c.opts.Logf("绑定物理网卡 %s 失败: %v", name, err)
		} else if idx != 0 {
			c.opts.Logf("检测到代理软件接管了默认路由，P2P 流量改为直接经物理网卡 %s 收发", name)
		}
	}
	if idx == 0 {
		return net.DefaultResolver
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 2 * time.Second, Control: func(_, _ string, rc syscall.RawConn) error {
				return bindToInterface(rc, idx)
			}}
			var err error
			for _, s := range bypassDNSServers {
				var conn net.Conn
				if conn, err = d.DialContext(ctx, "udp4", s); err == nil {
					return conn, nil
				}
			}
			return nil, err
		},
	}
}
