package magicsock

import (
	"net/netip"
	"testing"
	"time"
)

func TestIsLAN(t *testing.T) {
	c := &Conn{lanPrefixes: []netip.Prefix{
		netip.MustParsePrefix("240e:30a:401:2000::/64"),
		netip.MustParsePrefix("203.0.113.0/24"),
	}}
	for addr, want := range map[string]bool{
		"192.168.2.15":            true,
		"10.1.2.3":                true,
		"172.20.0.1":              true,
		"fd12::1":                 true,
		"240e:30a:401:2000::abcd": true, // 同一路由器下的 IPv6，前缀相同
		"203.0.113.9":             true, // 与本机网卡同网段的公网 IPv4
		"240e:30a:401:2001::1":    false,
		"112.102.46.7":            false,
		"2001:db8::1":             false,
	} {
		if got := c.isLANLocked(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isLAN(%s) = %v, 期望 %v", addr, got, want)
		}
	}
}

func TestBetterPath(t *testing.T) {
	ms := time.Millisecond
	cases := []struct {
		name   string
		lanNew bool
		lat    time.Duration
		lanCur bool
		cur    time.Duration
		want   bool
	}{
		{"同类：快不到 20% 不换", false, 9 * ms, false, 10 * ms, false},
		{"同类：明显更快才换", false, 5 * ms, false, 10 * ms, true},
		{"同类：差不到 1ms 不换", true, 500 * time.Microsecond, true, 1200 * time.Microsecond, false},
		{"换到局域网：延迟相近", true, 17 * ms, false, 16 * ms, true},
		{"换到局域网：稍慢也换", true, 25 * ms, false, 16 * ms, true},
		{"换到局域网：慢太多不换", true, 40 * ms, false, 16 * ms, false},
		{"离开局域网：延迟相近不换", false, 15 * ms, true, 17 * ms, false},
		{"离开局域网：公网明显更快才换", false, 5 * ms, true, 30 * ms, true},
	}
	for _, c := range cases {
		if got := betterPath(c.lanNew, c.lat, c.lanCur, c.cur); got != c.want {
			t.Errorf("%s：betterPath = %v，期望 %v", c.name, got, c.want)
		}
	}
}
