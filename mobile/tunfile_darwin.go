//go:build darwin

package mesh

import (
	"os"

	"golang.zx2c4.com/wireguard/tun"
)

// createTUN 用 PacketTunnelProvider 交来的 utun fd 创建网卡（iOS；macOS 只用于测试编译）。
func createTUN(fd int) (tun.Device, error) {
	return tun.CreateTUNFromFile(os.NewFile(uintptr(fd), "/dev/tun"), 0)
}
