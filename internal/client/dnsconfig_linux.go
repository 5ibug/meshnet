package client

import (
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
)

// configureDNS 通过 systemd-resolved 把 .mesh 域名的查询发给 MagicDNS（只作用于虚拟网卡）。
func configureDNS(ifname string, ip netip.Addr, suffix string) (func(), error) {
	if _, err := exec.LookPath("resolvectl"); err != nil {
		return nil, errors.New("没有 systemd-resolved（resolvectl），请手动把 ." + suffix + " 域名的 DNS 指向 " + ip.String())
	}
	for _, args := range [][]string{{"dns", ifname, ip.String()}, {"domain", ifname, "~" + suffix}} {
		if out, err := exec.Command("resolvectl", args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("resolvectl %v: %v: %s", args, err, out)
		}
	}
	return func() { exec.Command("resolvectl", "revert", ifname).Run() }, nil
}
