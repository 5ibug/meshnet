package portmap

import (
	"errors"
	"net/netip"
	"os/exec"
	"strings"
)

// DefaultGateway 用 route 命令查询 IPv4 默认网关。
func DefaultGateway() (netip.Addr, error) {
	out, err := exec.Command("/sbin/route", "-n", "get", "-inet", "default").Output()
	if err != nil {
		return netip.Addr{}, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && k == "gateway" {
			if a, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil && a.Is4() {
				return a, nil
			}
		}
	}
	return netip.Addr{}, errors.New("没有默认网关")
}
