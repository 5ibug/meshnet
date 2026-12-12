//go:build !darwin && !linux && !windows

package client

import (
	"errors"
	"net/netip"
)

func configureDNS(string, netip.Addr, string) (func(), error) {
	return nil, errors.New("当前系统不支持自动配置 MagicDNS")
}
