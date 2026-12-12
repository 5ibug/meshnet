package magicsock

import (
	"net/netip"
	"testing"
)

func TestProbeQuality(t *testing.T) {
	p := &peer{}
	a := netip.MustParseAddrPort("1.2.3.4:41700")
	rec := func(ok ...bool) {
		for _, o := range ok {
			p.recordProbeLocked(a, o)
		}
	}
	check := func(step string, degraded bool, copies int) {
		t.Helper()
		if p.degraded != degraded || max(p.copies, 1) != copies {
			t.Fatalf("%s: degraded=%v copies=%d，期望 degraded=%v copies=%d", step, p.degraded, p.copies, degraded, copies)
		}
	}

	rec(false, true, true)
	check("样本不足时不下结论", false, 1)
	rec(true, true, true, true, true, true, true)
	check("10 次丢 1 次（10%）发 2 份", false, 2)
	rec(false, false)
	check("12 次丢 3 次（25%）发 3 份", false, 3)
	rec(false, false, false, false)
	check("16 次丢 7 次仍不过半", false, 3)
	rec(false, false)
	check("18 次丢 9 次（50%）仍不过半", false, 3)
	rec(false)
	check("丢包过半改走中继", true, 3)

	rec(true, true, true, true, true, true, true, true, true)
	check("连续成功不足 10 次不恢复", true, 3)
	rec(true)
	check("连续 10 次成功恢复直连、发 1 份", false, 1)
	rec(false, true, true, true, false)
	check("恢复后零星丢包只增加份数，不会立刻改走中继", false, 2)

	p.recordProbeLocked(netip.MustParseAddrPort("5.6.7.8:41700"), true)
	check("换地址后重新统计", false, 1)
	if len(p.probes) != 1 {
		t.Fatal("换地址后应清空记录")
	}
}

func TestCopiesFor(t *testing.T) {
	for _, c := range []struct{ lost, n, want int }{
		{0, 5, 1}, {5, 5, 1}, {0, 20, 1}, {1, 20, 2}, {3, 20, 2}, {4, 20, 3}, {9, 20, 3},
	} {
		if got := copiesFor(c.lost, c.n); got != c.want {
			t.Errorf("copiesFor(%d,%d)=%d, want %d", c.lost, c.n, got, c.want)
		}
	}
}
