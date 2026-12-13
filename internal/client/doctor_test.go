package client

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/update"
)

func levels(cs []Check) map[string]string {
	out := map[string]string{}
	for _, c := range cs {
		out[c.ID] = c.Level
	}
	return out
}

func TestDiagnoseHealthy(t *testing.T) {
	st := &Status{
		State: "running", Version: "0.6.3", User: "alice", Server: "https://mesh.example.com",
		Self: protocol.Node{Name: "laptop", IP: netip.MustParseAddr("10.88.0.1")}, DNSName: "laptop.mesh",
		RelayConnected: true, NAT: "easy",
		Peers: []PeerInfo{
			{Name: "nas", IP: netip.MustParseAddr("10.88.0.2"), Online: true, Path: "direct", LatencyMs: 11.6},
			{Name: "phone", IP: netip.MustParseAddr("10.88.0.3")},
		},
	}
	var asked string
	resolve := func(_ context.Context, host string) ([]string, error) {
		asked = host
		return []string{"10.88.0.1"}, nil
	}
	cs := diagnoseStatus(context.Background(), st, resolve)
	for id, lv := range levels(cs) {
		if lv != CheckOK {
			t.Errorf("%s 应为 ok，实际 %s", id, lv)
		}
	}
	if asked != "laptop.mesh" {
		t.Fatalf("应解析本机域名，实际 %q", asked)
	}
	r := &DiagReport{Checks: cs, Version: "0.6.3"}
	if r.Failed() {
		t.Fatal("全部正常时不应失败")
	}
	text := r.Text()
	for _, want := range []string{"✓ 登录与连接：已连接，账号 alice", "nas（10.88.0.2）：直连，12 ms", "1 台在线，全部直连"} {
		if !strings.Contains(text, want) {
			t.Errorf("报告中缺少 %q:\n%s", want, text)
		}
	}
}

func TestDiagnoseProblems(t *testing.T) {
	st := &Status{
		State: "running", Version: "0.6.2", Update: &update.Info{Version: "0.6.3"},
		Self: protocol.Node{Name: "pc", IP: netip.MustParseAddr("10.88.0.5")}, DNSName: "pc.mesh",
		SyncError: "connection refused", ApplyError: "添加子网路由 192.168.1.0/24 失败", NAT: "hard",
		Peers: []PeerInfo{{Name: "nas", Online: true, Path: "relay", LossPct: 12}},
	}
	resolve := func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") }
	got := levels(diagnoseStatus(context.Background(), st, resolve))
	want := map[string]string{
		"version": CheckWarn, "server": CheckFail, "relay": CheckFail, "config": CheckWarn,
		"dns": CheckWarn, "nat": CheckWarn, "peers": CheckWarn,
	}
	for id, lv := range want {
		if got[id] != lv {
			t.Errorf("%s 应为 %s，实际 %s", id, lv, got[id])
		}
	}

	// 有端口映射时对称型 NAT 也能直连
	st.PortMap = "UPnP"
	if c := checkNAT(st); c.Level != CheckOK {
		t.Errorf("有端口映射时应为 ok，实际 %s", c.Level)
	}
	// 系统 DNS 没配置成功时不再解析
	st.MagicDNSError = "NRPT 写入失败"
	called := false
	c := checkDNS(context.Background(), st, func(context.Context, string) ([]string, error) { called = true; return nil, nil })
	if c.Level != CheckWarn || called {
		t.Errorf("MagicDNS 未启用时应直接提示，level=%s called=%v", c.Level, called)
	}
}

func TestDiagnoseNotConnected(t *testing.T) {
	cs := diagnoseStatus(context.Background(), &Status{State: "needs_login", Version: "0.6.3"}, nil)
	got := levels(cs)
	if got["login"] != CheckFail || got["server"] != CheckSkip || got["peers"] != CheckSkip {
		t.Fatalf("未登录时应提示登录并跳过后续检查: %v", got)
	}
}

func TestDiagnoseServiceDown(t *testing.T) {
	addr := filepath.Join(t.TempDir(), "none.sock")
	if strings.HasPrefix(DefaultLocalAPI(), "127.") {
		addr = "127.0.0.1:1" // Windows：没有进程监听的端口
	}
	r := Diagnose(context.Background(), &LocalClient{Addr: addr}, nil)
	if !r.Failed() || r.Checks[0].ID != "service" || r.Checks[0].Hint == "" {
		t.Fatalf("后台服务没运行时应失败并给出建议: %+v", r.Checks)
	}
}
