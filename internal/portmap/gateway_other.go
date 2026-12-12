//go:build !linux && !darwin && !windows

package portmap

import (
	"errors"
	"net/netip"
)

func DefaultGateway() (netip.Addr, error) { return netip.Addr{}, errors.New("不支持") }
