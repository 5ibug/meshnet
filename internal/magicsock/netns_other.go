//go:build !darwin && !linux && !windows

package magicsock

import (
	"errors"
	"net"
	"syscall"
)

func bindToInterface(syscall.RawConn, int) error { return errors.ErrUnsupported }

func bindUDPConn(*net.UDPConn, int) error { return errors.ErrUnsupported }

const supportsBypass = false
