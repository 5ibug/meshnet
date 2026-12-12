package magicsock

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// bindToInterface 用 SO_BINDTODEVICE 让套接字只从指定网卡收发（绕过代理软件的 TUN 默认路由）。
// 需要 root / CAP_NET_RAW；ifIndex 为 0 时解除绑定。
func bindToInterface(rc syscall.RawConn, ifIndex int) error {
	name := ""
	if ifIndex != 0 {
		ifc, err := net.InterfaceByIndex(ifIndex)
		if err != nil {
			return err
		}
		name = ifc.Name
	}
	var serr error
	err := rc.Control(func(fd uintptr) {
		serr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, name)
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
