package magicsock

import (
	"net/netip"
	"testing"
)

func TestClassifyNAT(t *testing.T) {
	ap := netip.MustParseAddrPort
	local := []netip.AddrPort{ap("192.168.1.2:41700")}
	cases := []struct {
		mapped []netip.AddrPort
		want   string
	}{
		{nil, ""},
		{[]netip.AddrPort{ap("1.2.3.4:41700")}, ""},
		{[]netip.AddrPort{ap("1.2.3.4:41700"), ap("1.2.3.4:41700")}, "easy"},
		{[]netip.AddrPort{ap("1.2.3.4:41700"), ap("1.2.3.4:50000")}, "hard"},
		{[]netip.AddrPort{ap("192.168.1.2:41700")}, "none"},
	}
	for _, c := range cases {
		if got := classifyNAT(c.mapped, local); got != c.want {
			t.Errorf("classifyNAT(%v) = %q, want %q", c.mapped, got, c.want)
		}
	}
}

func TestSkipInterface(t *testing.T) {
	for name, want := range map[string]bool{
		"en0": false, "eth0": false, "以太网": false, "WLAN": false, "vEthernet (External)": false,
		"utun3": true, "tun0": true, "Clash": true, "Meta": true, "sing-box": true, "wg0": true,
		"docker0": true, "vEthernet (Default Switch)": true, "vEthernet (WSL)": true, "MeshNet": true,
	} {
		if got := skipInterface(name); got != want {
			t.Errorf("skipInterface(%q) = %v，期望 %v", name, got, want)
		}
	}
}
