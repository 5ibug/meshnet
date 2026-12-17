// 测试用的 fakeHost 按 Android 的 Host 接口实现；iOS 上 Host 的签名不同，测试只在其他平台运行。
//go:build !ios

package mesh

import (
	"encoding/json"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// fakeHost 实现本平台（测试在非 iOS 上运行，即 Android 版）的 Host。
type fakeHost struct {
	mu   sync.Mutex
	logs []string
}

func (h *fakeHost) OpenTUN(string) (int32, error)      { return -1, nil }
func (h *fakeHost) UpdateRoutes(string) (int32, error) { return -1, nil }
func (h *fakeHost) ProtectFD(int32) bool               { return true }
func (h *fakeHost) OnStatus(string)                    {}
func (h *fakeHost) Log(msg string) {
	h.mu.Lock()
	h.logs = append(h.logs, msg)
	h.mu.Unlock()
}

func newTestEngine(t *testing.T, st *client.State) *Engine {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if st != nil {
		if err := st.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	e, err := NewEngine(&Config{StatePath: path, Hostname: "phone", Version: "0.0.0-test"}, &fakeHost{})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNewEngineValidates(t *testing.T) {
	if _, err := NewEngine(nil, &fakeHost{}); err == nil {
		t.Error("缺少 Config 时应报错")
	}
	if _, err := NewEngine(&Config{}, &fakeHost{}); err == nil {
		t.Error("缺少 StatePath 时应报错")
	}
	if _, err := NewEngine(&Config{StatePath: "x"}, nil); err == nil {
		t.Error("缺少 Host 时应报错")
	}
}

func TestStartNeedsLogin(t *testing.T) {
	e := newTestEngine(t, nil)
	if err := e.Start(); err == nil {
		t.Fatal("未登录时 Start 应报错")
	}
	if e.Running() {
		t.Fatal("Start 失败后不应处于运行状态")
	}
}

func status(t *testing.T, e *Engine) client.Status {
	t.Helper()
	var s client.Status
	if err := json.Unmarshal([]byte(e.Status()), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// 已登录但系统 VPN 没打开（引擎没运行）时，状态是 stopped，不是核心按 state.json 推断的 starting。
func TestStatusStoppedWhenNotRunning(t *testing.T) {
	if got := status(t, newTestEngine(t, nil)).State; got != "needs_login" {
		t.Errorf("未登录: state = %q，期望 needs_login", got)
	}
	e := newTestEngine(t, &client.State{Server: "https://example.invalid", Token: "t"})
	if got := status(t, e).State; got != "stopped" {
		t.Errorf("已登录未连接: state = %q，期望 stopped", got)
	}
}

func TestPeerRoutes(t *testing.T) {
	p := netip.MustParsePrefix
	nm := &protocol.NetMap{Peers: []protocol.Node{
		{Routes: []netip.Prefix{p("192.168.1.0/24"), p("10.10.0.0/16")}},
		{Routes: []netip.Prefix{p("192.168.1.0/24"), p("192.168.1.0/25")}},
		{},
	}}
	want := []netip.Prefix{p("10.10.0.0/16"), p("192.168.1.0/24"), p("192.168.1.0/25")}
	if got := peerRoutes(nm, true); !slices.Equal(got, want) {
		t.Errorf("peerRoutes = %v，期望 %v", got, want)
	}
	// 同一地址、不同长度的网段要排在一起，否则 Compact 去不掉重复，前后两次结果也不稳定
	nm2 := &protocol.NetMap{Peers: []protocol.Node{
		{Routes: []netip.Prefix{p("192.168.1.0/25"), p("192.168.1.0/24")}},
		{Routes: []netip.Prefix{p("192.168.1.0/24")}},
	}}
	if got := peerRoutes(nm2, true); !slices.Equal(got, []netip.Prefix{p("192.168.1.0/24"), p("192.168.1.0/25")}) {
		t.Errorf("peerRoutes 未按长度排序去重: %v", got)
	}
	if got := peerRoutes(nm, false); len(got) != 0 {
		t.Errorf("不接受转发网段时应为空，得到 %v", got)
	}
}

func TestSetNetwork(t *testing.T) {
	e := newTestEngine(t, nil)
	if _, err := e.net.localAddrs(); err == nil {
		t.Error("宿主报告网络信息之前 localAddrs 应报错")
	}
	err := e.SetNetwork(`{"addrs":["192.168.1.23/24","fe80::1%wlan0/64","bad"],"dns":["192.168.1.1","fe80::1%wlan0","x"]}`)
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := e.net.localAddrs()
	if err != nil {
		t.Fatal(err)
	}
	wantAddrs := []netip.Prefix{netip.MustParsePrefix("192.168.1.23/24"), netip.MustParsePrefix("fe80::1/64")}
	if !slices.Equal(addrs, wantAddrs) {
		t.Errorf("addrs = %v，期望 %v", addrs, wantAddrs)
	}
	wantDNS := []netip.AddrPort{netip.MustParseAddrPort("192.168.1.1:53"), netip.MustParseAddrPort("[fe80::1]:53")}
	if got := e.net.upstreamDNS(); !slices.Equal(got, wantDNS) {
		t.Errorf("dns = %v，期望 %v", got, wantDNS)
	}
	if err := e.SetNetwork("{"); err == nil {
		t.Error("格式错误的 JSON 应报错")
	}
}

func TestStripZone(t *testing.T) {
	for in, want := range map[string]string{
		"fe80::1%wlan0/64": "fe80::1/64",
		"fe80::1%wlan0":    "fe80::1",
		"192.168.1.1/24":   "192.168.1.1/24",
		"2408::5":          "2408::5",
	} {
		if got := stripZone(in); got != want {
			t.Errorf("stripZone(%q) = %q，期望 %q", in, got, want)
		}
	}
}
