package magicsock

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// bindToInterface 让套接字只从指定网卡收发（绕过代理软件的 TUN 默认路由）。
func bindToInterface(rc syscall.RawConn, ifIndex int) error {
	var serr error
	err := rc.Control(func(fd uintptr) {
		// 双栈套接字：IPv6 选项覆盖 v6 与 v4 映射流量；IPv4 选项对 udp4 套接字生效
		e6 := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, ifIndex)
		e4 := unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, ifIndex)
		if e6 != nil && e4 != nil {
			serr = e4
		}
	})
	if err != nil {
		return err
	}
	return serr
}

func bindUDPConn(pc *net.UDPConn, ifIndex int) error {
	rc, err := pc.SyscallConn()
	if err != nil {
		return err
	}
	return bindToInterface(rc, ifIndex)
}

const supportsBypass = true
