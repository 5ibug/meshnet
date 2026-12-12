//go:build windows

package client

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"

	"golang.zx2c4.com/wireguard/tun"
)

var systemStatePath = filepath.Join(programData(), "MeshNet", "state.json")

func programData() string {
	if d := os.Getenv("ProgramData"); d != "" {
		return d
	}
	return `C:\ProgramData`
}

const ifName = "MeshNet"

// Windows：使用 wintun 驱动。需要把 wintun.dll（https://www.wintun.net）放在 meshnet.exe 同目录，
// 并以管理员身份运行。
func createOSTUN(self netip.Addr, prefix netip.Prefix, mtu int) (tun.Device, error) {
	dev, err := tun.CreateTUN(ifName, mtu)
	if err != nil {
		return nil, fmt.Errorf("%w（请确认 wintun.dll 与程序在同一目录，且以管理员身份运行）", err)
	}
	name, err := dev.Name()
	if err != nil {
		dev.Close()
		return nil, err
	}
	mask := net.IP(net.CIDRMask(prefix.Bits(), 32)).String()
	cmds := [][]string{
		{"netsh", "interface", "ipv4", "set", "address", "name=" + name, "source=static",
			"address=" + self.String(), "mask=" + mask, "gateway=none"},
		{"netsh", "interface", "ipv4", "set", "subinterface", name, fmt.Sprintf("mtu=%d", mtu), "store=active"},
	}
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			dev.Close()
			return nil, fmt.Errorf("%v: %v: %s", c, err, out)
		}
	}
	return dev, nil
}
