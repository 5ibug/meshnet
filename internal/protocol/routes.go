package protocol

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// MaxRoutes 是一台设备最多转发的网段数。
const MaxRoutes = 16

// CheckRoute 检查子网路由网段是否可用：必须是 IPv4、掩码不短于 /8、不能与虚拟网段重叠，
// 也不能是回环、组播、链路本地等特殊网段。
func CheckRoute(p, mesh netip.Prefix) error {
	if !p.IsValid() || !p.Addr().Is4() {
		return fmt.Errorf("%v 不是有效的 IPv4 网段", p)
	}
	if p != p.Masked() {
		return fmt.Errorf("%v 不是网段的起始地址，应为 %v", p, p.Masked())
	}
	if p.Bits() < 8 {
		return fmt.Errorf("%v 范围太大（掩码至少 /8）", p)
	}
	a := p.Addr()
	if a.IsLoopback() || a.IsMulticast() || a.IsLinkLocalUnicast() || a.IsUnspecified() || p.Overlaps(netip.MustParsePrefix("0.0.0.0/8")) ||
		p.Overlaps(netip.MustParsePrefix("224.0.0.0/3")) {
		return fmt.Errorf("%v 是特殊用途网段，不能转发", p)
	}
	if mesh.IsValid() && p.Overlaps(mesh) {
		return fmt.Errorf("%v 与虚拟网段 %v 重叠", p, mesh)
	}
	return nil
}

// privateRanges 是可以作为子网路由转发的私网地址段。
var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), // 运营商级 NAT（CGNAT）
}

// IsPrivateRoute 判断网段是否完全落在私网地址段内。
// 公共服务器默认只允许转发私网网段：转发公网网段等于把设备变成访问互联网的出口。
func IsPrivateRoute(p netip.Prefix) bool {
	for _, r := range privateRanges {
		if r.Bits() <= p.Bits() && r.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// ParseRoutes 解析逗号分隔的网段列表（如 "192.168.1.0/24,10.0.0.0/16"），检查后去重排序。
// 单个地址（如 192.168.1.5）按 /32 处理；空字符串返回空列表。
func ParseRoutes(s string, mesh netip.Prefix) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '，' }) {
		var p netip.Prefix
		var err error
		if strings.Contains(part, "/") {
			p, err = netip.ParsePrefix(part)
		} else {
			var a netip.Addr
			if a, err = netip.ParseAddr(part); err == nil {
				p = netip.PrefixFrom(a, a.BitLen())
			}
		}
		if err != nil {
			return nil, fmt.Errorf("网段格式错误: %q", part)
		}
		out = append(out, p)
	}
	return NormalizeRoutes(out, mesh)
}

// NormalizeRoutes 检查并去重排序网段列表。
func NormalizeRoutes(in []netip.Prefix, mesh netip.Prefix) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, p := range in {
		if err := CheckRoute(p, mesh); err != nil {
			return nil, err
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) > MaxRoutes {
		return nil, fmt.Errorf("最多转发 %d 个网段", MaxRoutes)
	}
	SortPrefixes(out)
	return out, nil
}

// SortPrefixes 按地址、掩码长度排序。
func SortPrefixes(ps []netip.Prefix) {
	slices.SortFunc(ps, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
}

// FormatRoutes 把网段列表格式化为逗号分隔的字符串。
func FormatRoutes(ps []netip.Prefix) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, ", ")
}
