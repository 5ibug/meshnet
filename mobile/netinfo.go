//go:build !ios

package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
)

// netInfo 是宿主报告的底层物理网络（Wi-Fi / 移动网络）信息。
//
// Android 11 起应用读不到网卡地址（net.Interfaces 失败），核心改用 client.Options.LocalAddrs 取本机地址、
// 用 UpstreamDNS 取上游 DNS。核心调用得很频繁（每 5 秒一次网络指纹，加上每次 DNS 查询），
// 所以由宿主在网络变化时推送（Engine.SetNetwork），这里缓存，核心直接读缓存，不跨 JNI。
type netInfo struct {
	mu    sync.RWMutex
	set   bool
	addrs []netip.Prefix
	dns   []netip.AddrPort
}

var errNoNetInfo = errors.New("宿主还没有报告网络信息")

func (n *netInfo) localAddrs() ([]netip.Prefix, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if !n.set {
		return nil, errNoNetInfo
	}
	return append([]netip.Prefix(nil), n.addrs...), nil
}

func (n *netInfo) upstreamDNS() []netip.AddrPort {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return append([]netip.AddrPort(nil), n.dns...)
}

// SetNetwork 由宿主在底层网络出现或变化时调用（包括连接前），更新缓存的本机地址和上游 DNS。
// infoJSON: {"addrs":["192.168.1.23/24","2408:…:5/64"],"dns":["192.168.1.1","2408:…:1"]}
// 地址就是 LinkProperties.linkAddresses，原样传入（链路本地、虚拟网段由核心过滤）；dns 是 LinkProperties.dnsServers。
// 没有可用网络时传 {"addrs":[],"dns":[]}。只更新缓存，网络切换时还要调用 NetworkChanged。
func (e *Engine) SetNetwork(infoJSON string) (err error) {
	defer recoverErr(&err)
	var in struct {
		Addrs []string `json:"addrs"`
		DNS   []string `json:"dns"`
	}
	if err := json.Unmarshal([]byte(infoJSON), &in); err != nil {
		return fmt.Errorf("网络信息格式错误: %w", err)
	}
	var addrs []netip.Prefix
	for _, s := range in.Addrs {
		if p, err := netip.ParsePrefix(stripZone(s)); err == nil {
			addrs = append(addrs, p)
		}
	}
	var dns []netip.AddrPort
	for _, s := range in.DNS {
		if a, err := netip.ParseAddr(stripZone(s)); err == nil {
			dns = append(dns, netip.AddrPortFrom(a, 53))
		}
	}
	e.net.mu.Lock()
	e.net.set, e.net.addrs, e.net.dns = true, addrs, dns
	e.net.mu.Unlock()
	return nil
}

// stripZone 去掉 IPv6 地址的作用域（fe80::1%wlan0/64 → fe80::1/64）。
func stripZone(s string) string {
	i := strings.IndexByte(s, '%')
	if i < 0 {
		return s
	}
	j := strings.IndexByte(s[i:], '/')
	if j < 0 {
		return s[:i]
	}
	return s[:i] + s[i+j:]
}
