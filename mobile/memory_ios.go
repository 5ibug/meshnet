//go:build ios

package mesh

import (
	"runtime"
	"runtime/debug"

	"golang.zx2c4.com/wireguard/device"
)

// tuneForExtension 限制内存：Packet Tunnel 扩展约 50MB 上限，超出会被系统直接结束。
// wireguard-go 的队列常量在 iOS 上是变量，必须在创建 device 之前设置。
func tuneForExtension() {
	runtime.GOMAXPROCS(2)
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(28 << 20)
	device.QueueOutboundSize = 256
	device.QueueInboundSize = 256
	device.QueueHandshakeSize = 128
	device.PreallocatedBuffersPerPool = 256
}
