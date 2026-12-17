//go:build !darwin && !linux

package mesh

import (
	"errors"

	"golang.zx2c4.com/wireguard/tun"
)

// createTUN：手机核心只用于 iOS 和 Android，其他系统上只为了能编译（go vet ./... 等）。
func createTUN(int) (tun.Device, error) {
	return nil, errors.New("手机核心只支持 iOS 和 Android")
}
