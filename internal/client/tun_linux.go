//go:build linux

package client

import (
	"fmt"
	"net/netip"
	"os/exec"

	"golang.zx2c4.com/wireguard/tun"
)

const systemStatePath = "/var/lib/meshnet/state.json"

// Linux：使用 /dev/net/tun，需要 root 或 CAP_NET_ADMIN。
func createOSTUN(self netip.Addr, prefix netip.Prefix, mtu int) (tun.Device, error) {
	dev, err := tun.CreateTUN("meshnet0", mtu)
	if err != nil {
		return nil, err
	}
	name, err := dev.Name()
	if err != nil {
		dev.Close()
		return nil, err
	}
	addr := netip.PrefixFrom(self, prefix.Bits()) // 带掩码的地址，内核会自动添加网段路由
	cmds := [][]string{
		{"ip", "addr", "replace", addr.String(), "dev", name},
		{"ip", "link", "set", "dev", name, "mtu", fmt.Sprint(mtu), "up"},
	}
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			dev.Close()
			return nil, fmt.Errorf("%v: %v: %s", c, err, out)
		}
	}
	return dev, nil
}

// addOSRoute / delOSRoute 添加、删除经虚拟网卡的路由（子网路由）。
func addOSRoute(tunName string, p netip.Prefix) error {
	return runCmd("ip", "route", "replace", p.String(), "dev", tunName)
}

func delOSRoute(tunName string, p netip.Prefix) error {
	return runCmd("ip", "route", "del", p.String(), "dev", tunName)
}

func runCmd(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s %v: %v: %s", name, args, err, out)
	}
	return nil
}
