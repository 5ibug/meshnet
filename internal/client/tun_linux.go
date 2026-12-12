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
