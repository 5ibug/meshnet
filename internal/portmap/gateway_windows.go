package portmap

import (
	"errors"
	"net/netip"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DefaultGateway 从已启用网卡的网关列表中返回第一个 IPv4 网关（跳过虚拟网卡）。
func DefaultGateway() (netip.Addr, error) {
	size := uint32(15000)
	for i := 0; i < 3; i++ {
		buf := make([]byte, size)
		aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, aa, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return netip.Addr{}, err
		}
		for a := aa; a != nil; a = a.Next {
			if a.OperStatus != windows.IfOperStatusUp {
				continue
			}
			for g := a.FirstGatewayAddress; g != nil; g = g.Next {
				sa, err := g.Address.Sockaddr.Sockaddr()
				if err != nil {
					continue
				}
				if s4, ok := sa.(*syscall.SockaddrInet4); ok {
					if gw := netip.AddrFrom4(s4.Addr); !gw.IsUnspecified() {
						return gw, nil
					}
				}
			}
		}
		break
	}
	return netip.Addr{}, errors.New("没有默认网关")
}
