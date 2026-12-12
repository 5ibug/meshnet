package protocol

import (
	"net/netip"
	"testing"
)

func TestParseRoutes(t *testing.T) {
	mesh := netip.MustParsePrefix("10.88.0.0/16")
	got, err := ParseRoutes("192.168.1.0/24, 10.0.0.0/16，192.168.1.0/24 172.16.5.9", mesh)
	if err != nil {
		t.Fatal(err)
	}
	if FormatRoutes(got) != "10.0.0.0/16, 172.16.5.9/32, 192.168.1.0/24" {
		t.Fatalf("got %v", got)
	}
	if got, err := ParseRoutes("", mesh); err != nil || len(got) != 0 {
		t.Fatalf("空字符串应返回空列表: %v %v", got, err)
	}
	for _, bad := range []string{"192.168.1.1/24", "10.88.5.0/24", "10.0.0.0/8x", "0.0.0.0/0", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "1.0.0.0/7", "fd00::/64", "abc"} {
		if _, err := ParseRoutes(bad, mesh); err == nil {
			t.Errorf("%s 应被拒绝", bad)
		}
	}
	if _, err := ParseRoutes("10.0.0.0/8", mesh); err == nil {
		t.Error("与虚拟网段重叠的 10.0.0.0/8 应被拒绝")
	}
}
