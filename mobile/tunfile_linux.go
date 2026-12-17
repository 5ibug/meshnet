//go:build linux

package mesh

import "golang.zx2c4.com/wireguard/tun"

// createTUN 用 VpnService 交来的 fd 创建网卡（Android）。
// Android 不允许应用使用 netlink 监视网卡，用不带监视的版本。
func createTUN(fd int) (tun.Device, error) {
	dev, _, err := tun.CreateUnmonitoredTUNFromFD(fd)
	return dev, err
}
