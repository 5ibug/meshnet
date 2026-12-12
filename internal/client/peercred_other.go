//go:build !darwin && !linux

package client

import "net"

func peerUID(*net.UnixConn) int { return -1 }
