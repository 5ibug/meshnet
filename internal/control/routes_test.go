package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"

	"github.com/5ibug/meshnet/internal/protocol"
)

func report(t *testing.T, base, token string, req protocol.ReportRequest) int {
	t.Helper()
	b, _ := json.Marshal(req)
	r, _ := http.NewRequest("POST", base+"/api/report", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func fetchNetMap(t *testing.T, base, token string) *protocol.NetMap {
	t.Helper()
	r, _ := http.NewRequest("GET", base+"/api/netmap?since=0", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var nm protocol.NetMap
	json.NewDecoder(res.Body).Decode(&nm)
	return &nm
}

func peerRoutes(nm *protocol.NetMap, name string) []netip.Prefix {
	for _, p := range nm.Peers {
		if p.Name == name {
			return p.Routes
		}
	}
	return nil
}

func TestSubnetRoutes(t *testing.T) {
	srv, err := New(Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	srv.CreateUser("alice", "alicepass", false)
	srv.CreateUser("bob", "bobpass1", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	nasTok, nas, _ := registerDevice(t, ts.URL, "alice", "alicepass", "nas")
	lapTok, _, _ := registerDevice(t, ts.URL, "alice", "alicepass", "laptop")
	lan := netip.MustParsePrefix("192.168.1.0/24")
	office := netip.MustParsePrefix("172.16.0.0/16")

	// 申请转发：无效的网段被忽略；未批准前其他设备看不到
	if c := report(t, ts.URL, nasTok, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Routes: []netip.Prefix{lan, office, netip.MustParsePrefix("10.88.0.0/24"), netip.MustParsePrefix("0.0.0.0/0")}}); c != http.StatusNoContent {
		t.Fatalf("上报失败: %d", c)
	}
	if r := peerRoutes(fetchNetMap(t, ts.URL, lapTok), "nas"); len(r) != 0 {
		t.Fatalf("未批准的网段不应下发: %v", r)
	}

	alice := newUserClient(t, ts.URL)
	alice.do("POST", "/user/api/login", map[string]string{"user": "alice", "password": "alicepass"}, nil)
	var devs []adminDevice
	alice.do("GET", "/user/api/devices", nil, &devs)
	var nasDev adminDevice
	for _, d := range devs {
		if d.Name == "nas" {
			nasDev = d
		}
	}
	if want := []netip.Prefix{office, lan}; !slices.Equal(nasDev.Routes, want) || len(nasDev.ApprovedRoutes) != 0 {
		t.Fatalf("用户面板中的申请不对: %v / %v", nasDev.Routes, nasDev.ApprovedRoutes)
	}

	// 只能批准申请过的网段
	if c := alice.do("PUT", "/user/api/devices/"+nas.ID+"/routes", map[string]any{"approved": []string{"10.10.0.0/16"}}, nil); c != http.StatusBadRequest {
		t.Fatalf("批准未申请的网段应返回 400，实际 %d", c)
	}
	// 其他账号不能批准
	bob := newUserClient(t, ts.URL)
	bob.do("POST", "/user/api/login", map[string]string{"user": "bob", "password": "bobpass1"}, nil)
	if c := bob.do("PUT", "/user/api/devices/"+nas.ID+"/routes", map[string]any{"approved": []string{"192.168.1.0/24"}}, nil); c != http.StatusNotFound {
		t.Fatalf("其他账号批准应返回 404，实际 %d", c)
	}

	if c := alice.do("PUT", "/user/api/devices/"+nas.ID+"/routes", map[string]any{"approved": []string{"192.168.1.0/24"}}, nil); c != http.StatusOK {
		t.Fatalf("批准失败: %d", c)
	}
	if r := peerRoutes(fetchNetMap(t, ts.URL, lapTok), "nas"); !slices.Equal(r, []netip.Prefix{lan}) {
		t.Fatalf("批准后应下发 %v，实际 %v", lan, r)
	}
	if nm := fetchNetMap(t, ts.URL, nasTok); !slices.Equal(nm.Self.Routes, []netip.Prefix{lan}) {
		t.Fatalf("转发设备自己的网络地图中应有已批准的网段: %v", nm.Self.Routes)
	}

	// 设备撤回申请：立即停止下发；再次申请时之前的批准仍然有效
	report(t, ts.URL, nasTok, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Routes: []netip.Prefix{office}})
	if r := peerRoutes(fetchNetMap(t, ts.URL, lapTok), "nas"); len(r) != 0 {
		t.Fatalf("撤回后不应下发: %v", r)
	}
	report(t, ts.URL, nasTok, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Routes: []netip.Prefix{lan, office}})
	if r := peerRoutes(fetchNetMap(t, ts.URL, lapTok), "nas"); !slices.Equal(r, []netip.Prefix{lan}) {
		t.Fatalf("重新申请后应恢复: %v", r)
	}

	// 管理员可以停用
	srv.mu.Lock()
	srv.users["bob"].Admin = true
	srv.mu.Unlock()
	adm := newAdminClient(t, ts.URL)
	adm.do("POST", "/admin/api/login", map[string]string{"user": "bob", "password": "bobpass1"}, true)
	if c, _ := adm.do("PUT", "/admin/api/devices/"+nas.ID+"/routes", map[string]any{"approved": []string{}}, true); c != http.StatusOK {
		t.Fatalf("管理员停用失败: %d", c)
	}
	if r := peerRoutes(fetchNetMap(t, ts.URL, lapTok), "nas"); len(r) != 0 {
		t.Fatalf("停用后不应下发: %v", r)
	}
}

// 已登录的设备在上报里改了系统标识（飞牛 fnOS 应用升级后开始报 "fnos"）：服务端更新，其他设备看到新的系统。
func TestReportUpdatesOS(t *testing.T) {
	srv, err := New(Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	nas, _, _ := registerDevice(t, ts.URL, "alice", "alicepass", "nas")
	pc, _, _ := registerDevice(t, ts.URL, "alice", "alicepass", "pc")
	osOf := func() string {
		for _, p := range fetchNetMap(t, ts.URL, pc).Peers {
			if p.Name == "nas" {
				return p.OS
			}
		}
		return ""
	}
	if got := osOf(); got != "linux" {
		t.Fatalf("登录时的系统 = %q", got)
	}
	ep := []netip.AddrPort{netip.MustParseAddrPort("192.168.1.5:41700")}
	for _, c := range []struct{ os, want string }{
		{"fnos", "fnos"},   // 认得的值：更新
		{"", "fnos"},       // 旧客户端不带这个字段：不变
		{"haiku", "fnos"},  // 不认得的值：忽略
		{"linux", "linux"}, // 改回来也可以
	} {
		if code := report(t, ts.URL, nas, protocol.ReportRequest{Endpoints: ep, OS: c.os}); code != http.StatusNoContent {
			t.Fatalf("上报失败 %d", code)
		}
		if got := osOf(); got != c.want {
			t.Fatalf("上报 os=%q 后系统 = %q，应为 %q", c.os, got, c.want)
		}
	}
}
