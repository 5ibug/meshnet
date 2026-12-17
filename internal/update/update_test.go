package update

import "testing"

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"v1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.2.0", "1.10.0", -1},
		{"2.0.0", "1.99.99", 1},
		{"1.0.0-beta", "1.0.0", -1},
		{"1.0.0-beta.2", "1.0.0-beta.10", -1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-beta", "1.0.0-beta.1", -1},
		{"dev", "0.0.1", -1},
		{"8c497f7", "dev", 0},
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := Compare(c.b, c.a); got != -c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
	for _, v := range []string{"1.2", "01.2.3", "1.2.3-", "a.b.c", "", "1.2.3-../../x", "1.2.3-a/b", "1.2.3-rc..1", "1.2.3-rc.", "1.2.3-a\\b"} {
		if Valid(v) {
			t.Errorf("Valid(%q) = true", v)
		}
	}
	for _, v := range []string{"1.2.3", "v1.2.3-beta.1", "1.2.3-rc-2.x"} {
		if !Valid(v) {
			t.Errorf("Valid(%q) = false", v)
		}
	}
}
