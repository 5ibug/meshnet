//go:build !darwin && !linux && !windows

package client

import (
	"errors"
	"net/netip"

	"golang.zx2c4.com/wireguard/tun"
)

const systemStatePath = "meshnet-state.json"

func createOSTUN(netip.Addr, netip.Prefix, int) (tun.Device, error) {
	return nil, errors.New("当前系统暂不支持")
}

func addOSRoute(string, netip.Prefix) error { return errors.ErrUnsupported }
func delOSRoute(string, netip.Prefix) error { return errors.ErrUnsupported }
