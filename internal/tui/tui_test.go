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
