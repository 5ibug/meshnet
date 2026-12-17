//go:build !ios

package mesh

import (
	"encoding/json"
	"fmt"

	"github.com/5ibug/meshnet/internal/client"
)

// Host 由宿主实现（Android：MeshVpnService）。在 Go 的线程上调用，可以阻塞。
type Host interface {
	// OpenTUN 按 cfgJSON 建立系统 VPN（VpnService.Builder.establish），
	// 返回 detachFd() 得到的文件描述符，所有权交给 Go。
	// cfgJSON: {"ip":"10.88.0.7","prefix":"10.88.0.0/16","mtu":1280,"dns":"10.88.255.254","dns_suffix":"mesh","routes":[...]}
	OpenTUN(cfgJSON string) (int32, error)
	// UpdateRoutes 在对端子网路由变化时调用（cfgJSON 与 OpenTUN 相同，routes 已更新）。
	// 宿主用新配置重新 establish，返回新的 fd（所有权交给 Go，旧 fd 由 Go 关闭）。
	UpdateRoutes(cfgJSON string) (int32, error)
	// ProtectFD 让套接字绕过 VPN（VpnService.protect）。
	// 目前核心只对 MagicDNS 转发上游 DNS 的套接字调用（上游 DNS 可能被子网路由覆盖）。
	ProtectFD(fd int32) bool
	// OnStatus 推送 Status() 的 JSON（目前只在虚拟网卡建立时推送一次，界面应定时调用 Status）。
	OnStatus(statusJSON string)
	// Log 输出一行日志。
	Log(msg string)
}

// platform 保存宿主报告的底层网络信息（见 SetNetwork）。
type platform struct {
	net netInfo
}

// platformOptions：Android 11 起读不到网卡地址，本机地址和上游 DNS 由宿主通过 SetNetwork 提供；
// 转发上游 DNS 的套接字要 protect，避免绕回 VPN。
func (e *Engine) platformOptions(o *client.Options) {
	o.LocalAddrs = e.net.localAddrs
	o.UpstreamDNS = e.net.upstreamDNS
	o.Protect = e.protect
}

// Stop 停止连接并等待退出（最多 10 秒），关闭虚拟网卡（系统 VPN 随之断开）。
func (e *Engine) Stop() { e.stop() }

// protect 是 client.Options.Protect：让核心创建的套接字绕过 VPN。
func (e *Engine) protect(fd int) error {
	if !e.host.ProtectFD(int32(fd)) {
		return fmt.Errorf("VpnService.protect(%d) 失败", fd)
	}
	return nil
}

// updateSystemRoutes 让宿主用新路由重新建立系统 VPN，并换用新的 fd。
func (e *Engine) updateSystemRoutes(cfg tunConfig) error {
	b, _ := json.Marshal(cfg)
	fd, err := e.host.UpdateRoutes(string(b))
	if err != nil {
		return err
	}
	if err := e.tun.attach(int(fd)); err != nil {
		return fmt.Errorf("换用新的虚拟网卡失败: %w", err)
	}
	return nil
}
