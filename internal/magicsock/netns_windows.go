package magicsock

import (
	"encoding/binary"
	"net"
	"syscall"

	"golang.org/x/sys/windows"
)

// Windows 的 IP_UNICAST_IF / IPV6_UNICAST_IF：指定发包使用的网卡（收包不受影响）。
// IPv4 选项的网卡序号要求网络字节序，IPv6 为主机字节序。ifIndex 为 0 时恢复按路由表选择。
const (
	ipUnicastIf   = 31
	ipv6UnicastIf = 31
)

func bindToInterface(rc syscall.RawConn, ifIndex int) error {
	var e4, e6 error
	err := rc.Control(func(fd uintptr) {
		var be [4]byte
		binary.BigEndian.PutUint32(be[:], uint32(ifIndex))
		v4 := int(binary.NativeEndian.Uint32(be[:]))
		e4 = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIf, v4)
		e6 = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, ipv6UnicastIf, ifIndex)
	})
	if err != nil {
		return err
	}
	if e4 != nil && e6 != nil {
		return e4
	}
	return nil
}

func bindUDPConn(pc *net.UDPConn, ifIndex int) error {
	rc, err := pc.SyscallConn()
	if err != nil {
		return err
	}
	return bindToInterface(rc, ifIndex)
}

const supportsBypass = true
