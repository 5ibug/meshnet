package control

import "testing"

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"ALICE-PC":                             "alice-pc",
		"小明的电脑":                                "小明的电脑",
		"MacBook Pro.local":                    "macbook-pro",
		"  my_server  ":                        "my-server",
		"!!!":                                  "device",
		"设备 A1":                                "设备-a1",
		"abcdefghijklmnopqrstuvwxyz0123456789": "abcdefghijklmnopqrstuvwxyz012345",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}
