//go:build darwin

package client

import (
	"fmt"
	"net/netip"
	"os/exec"

	"golang.zx2c4.com/wireguard/tun"
)

const systemStatePath = "/Library/Application Support/MeshNet/state.json"

// macOS：使用系统自带的 utun 虚拟网卡。
func createOSTUN(self netip.Addr, prefix netip.Prefix, mtu int) (tun.Device, error) {
	dev, err := tun.CreateTUN("utun", mtu)
	if err != nil {
		return nil, err
	}
	name, err := dev.Name()
	if err != nil {
		dev.Close()
		return nil, err
	}
	cmds := [][]string{
		// utun 是点对点接口，本端/对端地址都填自己
		{"ifconfig", name, "inet", self.String(), self.String(), "netmask", "255.255.255.255", "mtu", fmt.Sprint(mtu), "up"},
		// 虚拟网段路由到 utun（网卡关闭时系统自动删除）
		{"route", "-q", "-n", "add", "-inet", prefix.String(), "-interface", name},
	}
	if err := runAll(cmds); err != nil {
		dev.Close()
		return nil, err
	}
	return dev, nil
}

func runAll(cmds [][]string) error {
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %v: %s", c, err, out)
		}
	}
	return nil
}

// addOSRoute / delOSRoute 添加、删除经虚拟网卡的路由（子网路由）。
func addOSRoute(tunName string, p netip.Prefix) error {
	return runAll([][]string{{"route", "-q", "-n", "add", "-inet", p.String(), "-interface", tunName}})
}

func delOSRoute(tunName string, p netip.Prefix) error {
	return runAll([][]string{{"route", "-q", "-n", "delete", "-inet", p.String(), "-interface", tunName}})
}
