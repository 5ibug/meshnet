//go:build ios

package mesh

import (
	"encoding/json"

	"github.com/5ibug/meshnet/internal/client"
)

// Host 由宿主实现（iOS：PacketTunnelProvider）。在 Go 的线程上调用，可以阻塞。
type Host interface {
	// OpenTUN 按 cfgJSON 设置系统 VPN（setTunnelNetworkSettings）并返回 utun 的文件描述符（所有权交给 Go）。
	// cfgJSON: {"ip":"10.88.0.7","prefix":"10.88.0.0/16","mtu":1280,"dns":"10.88.255.254","dns_suffix":"mesh","routes":[...]}
	OpenTUN(cfgJSON string) (int32, error)
	// UpdateRoutes 在对端子网路由变化时调用（routesJSON 为网段数组），宿主重新设置 includedRoutes，
	// 继续使用原来的 utun。
	UpdateRoutes(routesJSON string) error
	// ProtectFD 让套接字绕过 VPN（Android 用；iOS 返回 true，核心在 iOS 上不会调用）。
	ProtectFD(fd int32) bool
	// OnStatus 推送 Status() 的 JSON（目前只在虚拟网卡建立时推送一次）。
	OnStatus(statusJSON string)
	// Log 输出一行日志。
	Log(msg string)
}

// platform 在 iOS 上没有额外状态。
type platform struct{}

// platformOptions：iOS 扩展可以枚举网卡、读系统 DNS，用核心的默认实现。
func (e *Engine) platformOptions(*client.Options) {}

// Stop 停止连接并等待退出（最多 10 秒），关闭虚拟网卡。
// userInitiated 对应 stopTunnel 的原因是否为用户操作，目前不影响行为。
func (e *Engine) Stop(userInitiated bool) { e.stop() }

// updateSystemRoutes 让宿主在原来的 utun 上重设 includedRoutes。
func (e *Engine) updateSystemRoutes(cfg tunConfig) error {
	b, _ := json.Marshal(cfg.Routes)
	return e.host.UpdateRoutes(string(b))
}
