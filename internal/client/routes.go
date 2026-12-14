package client

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/magicsock"
	"github.com/5ibug/meshnet/internal/protocol"
)

// 子网路由的访问端：把其他设备转发的网段加入 WireGuard 的 AllowedIPs 和系统路由表。

// advertised 返回本机申请转发的网段。
func (e *engine) advertised() []netip.Prefix {
	e.prefs.Lock()
	defer e.prefs.Unlock()
	return slices.Clone(e.prefs.advertise)
}

func (e *engine) acceptingRoutes() bool {
	e.prefs.Lock()
	defer e.prefs.Unlock()
	return e.prefs.accept
}

// setPrefs 修改子网路由设置：立即上报新的申请，并重新应用其他设备的路由。
func (e *engine) setPrefs(advertise []netip.Prefix, accept bool) {
	e.prefs.Lock()
	e.prefs.advertise, e.prefs.accept = slices.Clone(advertise), accept
	e.prefs.Unlock()
	select {
	case e.reportNow <- struct{}{}:
	default:
	}
	e.reapplyRoutes()
}

// reapplyRoutes 用最近一次的网络地图重新计算路由（设置或本机网络变化后调用）。
func (e *engine) reapplyRoutes() {
	e.applyMu.Lock()
	nm := e.lastNM
	e.applyMu.Unlock()
	if nm != nil {
		if err := e.apply(nm); err != nil {
			e.opts.logf("应用子网路由失败: %v", err)
		}
	}
}

// acceptRoutes 决定经哪台设备访问哪些网段，并返回没有使用的网段及原因。
//
//   - 与本机所在局域网重叠的网段不用：在家时访问家里的设备应直接走局域网；
//   - 与本机自己转发的网段重叠的不用；
//   - 多台设备转发同一网段时只用一台：在线的优先，其次虚拟 IP 小的。
func (e *engine) acceptRoutes(nm *protocol.NetMap) (map[key.Public][]netip.Prefix, map[netip.Prefix]string) {
	out := map[key.Public][]netip.Prefix{}
	notes := map[netip.Prefix]string{}
	accept := e.acceptingRoutes()
	var local []netip.Prefix
	if accept {
		local = localPrefixes(e.tunName, e.opts.LocalAddrs)
	}
	peers := slices.Clone(nm.Peers)
	sort.SliceStable(peers, func(i, j int) bool {
		if peers[i].Online != peers[j].Online {
			return peers[i].Online
		}
		return peers[i].IP.Less(peers[j].IP)
	})
	claimed := map[netip.Prefix]bool{}
	for _, p := range peers {
		for _, r := range p.Routes {
			switch {
			case !accept:
				notes[r] = "本机设置为不使用其他设备转发的网段"
			case protocol.CheckRoute(r, nm.Prefix) != nil:
				notes[r] = "网段无效"
			case slices.ContainsFunc(local, r.Overlaps):
				notes[r] = "与本机所在局域网重叠，直接经局域网访问"
			case slices.ContainsFunc(nm.Self.Routes, r.Overlaps):
				notes[r] = "本机自己转发这个网段"
			case claimed[r]:
				// 另一台设备已经负责这个网段：只有它没有给出原因时才记录
				if _, ok := notes[r]; !ok {
					notes[r] = "已经由另一台设备转发"
				}
			default:
				claimed[r] = true
				out[p.NodeKey] = append(out[p.NodeKey], r)
				delete(notes, r)
			}
		}
	}
	return out, notes
}

// localPrefixes 返回本机各网卡所在的 IPv4 网段（不含本程序的虚拟网卡和回环网卡）。
// hook 不为空时用宿主提供的地址（见 Options.LocalAddrs）。
func localPrefixes(tunName string, hook func() ([]netip.Prefix, error)) []netip.Prefix {
	var addrs []netip.Prefix
	var err error
	if hook != nil {
		addrs, err = hook()
	} else {
		addrs, err = magicsock.InterfaceAddrs(func(name string) bool { return name == tunName })
	}
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ip := a.Addr().Unmap()
		if !ip.Is4() || ip.IsLinkLocalUnicast() || ip.IsLoopback() || a.Bits() <= 0 {
			continue
		}
		if p := netip.PrefixFrom(ip, a.Bits()).Masked(); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// syncOSRoutes 让系统路由表中经虚拟网卡的子网路由与 accepted 一致（测试中使用用户态网卡时不修改系统路由）。
// 添加失败的网段不记为已添加，返回错误；调用方稍后重新 apply 时会再次尝试。
func (e *engine) syncOSRoutes(accepted map[key.Public][]netip.Prefix) error {
	if e.opts.MakeTUN != nil {
		return nil
	}
	want := map[netip.Prefix]bool{}
	for _, rs := range accepted {
		for _, r := range rs {
			want[r] = true
		}
	}
	for r := range e.osRoutes {
		if !want[r] {
			if err := delOSRoute(e.tunName, r); err != nil {
				e.opts.logf("删除子网路由 %v 失败: %v", r, err)
			} else {
				e.opts.logf("子网路由：不再经虚拟网络访问 %v", r)
			}
			delete(e.osRoutes, r)
		}
	}
	var failed []error
	for r := range want {
		if e.osRoutes[r] {
			continue
		}
		if err := addOSRoute(e.tunName, r); err != nil {
			failed = append(failed, fmt.Errorf("添加子网路由 %v 失败: %w", r, err))
			continue
		}
		e.osRoutes[r] = true
		e.opts.logf("子网路由：经虚拟网络访问 %v", r)
	}
	return errors.Join(failed...)
}
