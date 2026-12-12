package tui

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/update"
)

func sample() *client.Status {
	return &client.Status{
		State: "running", Version: "dev", Server: "https://mesh.5ibug.net", User: "alice",
		Self:           protocol.Node{Name: "macbook", IP: netip.MustParseAddr("10.88.0.1")},
		DNSName:        "macbook.mesh",
		RelayConnected: true, NAT: "easy", PortMap: "1.2.3.4:41000",
		Peers: []client.PeerInfo{
			{Name: "办公室台式机", DNSName: "xn--abc.mesh", IP: netip.MustParseAddr("10.88.0.2"), OS: "windows", Online: true, Path: "direct", Addr: "1.2.3.4:5", LatencyMs: 3.2, RxBytes: 12345, TxBytes: 999},
			{Name: "nas", IP: netip.MustParseAddr("10.88.0.3"), OS: "linux", Online: true, Path: "relay"},
			{Name: "phone", IP: netip.MustParseAddr("10.88.0.4"), OS: "linux", Path: "offline", LastSeen: time.Now().Add(-2 * time.Hour)},
		},
	}
}

func TestViews(t *testing.T) {
	cases := map[string]*model{
		"running":     {st: sample(), width: 100, height: 30},
		"update":      {st: &client.Status{State: "stopped", Version: "0.3.0", Update: &update.Info{Version: "0.4.0", Force: true}}, width: 80, height: 24},
		"needs_login": {st: &client.Status{State: "needs_login"}, width: 80, height: 24},
		"logging_in":  {st: &client.Status{State: "logging_in", AuthURL: "https://x/a", AuthCode: "ABCD-EFGH"}, width: 80, height: 24},
		"stopped":     {st: &client.Status{State: "stopped", User: "alice", Server: "https://s"}, width: 80, height: 24},
		"starting":    {st: &client.Status{State: "starting", Error: "连接超时"}, width: 80, height: 24},
		"no daemon":   {err: client.ErrNotRunning, width: 80, height: 24},
		"other err":   {err: errors.New("boom"), width: 40, height: 10},
	}
	routes := sample()
	lan, office := netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("172.16.0.0/16")
	routes.AdvertiseRoutes = []netip.Prefix{lan, office}
	routes.Self.Routes = []netip.Prefix{lan}
	routes.Peers[1].Routes = []client.RouteInfo{{Prefix: netip.MustParsePrefix("192.168.50.0/24"), Active: true}, {Prefix: lan, Note: "与本机所在局域网重叠"}}
	cases["routes"] = &model{st: routes, width: 110, height: 30}
	if v := cases["routes"].View(); !strings.Contains(v, "转发局域网 192.168.1.0/24") || !strings.Contains(v, "申请转发 172.16.0.0/16") ||
		!strings.Contains(v, "经 nas 访问局域网 192.168.50.0/24") || !strings.Contains(v, "未使用：与本机所在局域网重叠") {
		t.Fatalf("子网路由显示不完整:\n%s", v)
	}
	for name, m := range cases {
		v := m.View()
		if strings.TrimSpace(v) == "" {
			t.Fatalf("%s: empty view", name)
		}
		if testing.Verbose() {
			t.Logf("---- %s ----\n%s", name, v)
		}
	}
}
