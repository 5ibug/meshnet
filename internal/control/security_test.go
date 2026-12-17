package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

// loginFrom 以来源地址 ip（经 X-Forwarded-For 模拟）登录用户面板，返回状态码。
func loginFrom(t *testing.T, base, ip, user, pw string) int {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"user": user, "password": pw})
	req, _ := http.NewRequest("POST", base+"/user/api/login", bytes.NewReader(b))
	req.Header.Set(userHeader, "1")
	req.Header.Set("X-Forwarded-For", ip)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestLoginFailuresBounded(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 不存在或不合法的用户名不留下失败记录，记录表不会被任意用户名撑大
	for i := 0; i < 15; i++ {
		loginFrom(t, ts.URL, fmt.Sprintf("198.51.100.%d", i), fmt.Sprintf("nobody%d", i), "x")
		loginFrom(t, ts.URL, fmt.Sprintf("198.51.100.%d", i), strings.Repeat("a", 5000), "x")
	}
	srv.mu.Lock()
	n := len(srv.admin.fails)
	srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("不存在的账号不应记录失败次数，现在有 %d 条", n)
	}
}

func TestLockoutIsPerSource(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	attacker, owner := "203.0.113.9", "198.51.100.7"
	for i := 0; i < maxLoginFails; i++ {
		if c := loginFrom(t, ts.URL, attacker, "alice", "wrong"); c != 401 {
			t.Fatalf("第 %d 次密码错误应返回 401，实际 %d", i+1, c)
		}
	}
	if c := loginFrom(t, ts.URL, attacker, "alice", "alicepass"); c != 429 {
		t.Fatalf("攻击者来源应被锁定，实际 %d", c)
	}
	if c := loginFrom(t, ts.URL, owner, "alice", "alicepass"); c != 200 {
		t.Fatalf("别人输错密码不应把账号主人锁在外面，实际 %d", c)
	}
}

func TestPasswordRateLimitPerSource(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	got429 := false
	for i := 0; i < 30 && !got429; i++ {
		// 每次换一个用户名，避开按账号的锁定，只测按来源的频率限制
		got429 = loginFrom(t, ts.URL, "203.0.113.50", fmt.Sprintf("user%d", i), "x") == 429
	}
	if !got429 {
		t.Fatal("同一来源大量校验密码应被限速")
	}
	if c := loginFrom(t, ts.URL, "198.51.100.8", "alice", "alicepass"); c != 200 {
		t.Fatalf("其他来源不受影响，实际 %d", c)
	}
}

func TestClientIP(t *testing.T) {
	srv, _ := New(Options{ClientIPHeader: "Ali-Real-Client-Ip", Logf: t.Logf})
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	if ip := srv.clientIP(r); ip != "192.0.2.1" {
		t.Fatalf("没有转发头时应取对端地址，实际 %s", ip)
	}
	// 客户端自己填的第一项不可信，取代理追加的最后一项
	r.Header.Add("X-Forwarded-For", "1.2.3.4, 203.0.113.5")
	if ip := srv.clientIP(r); ip != "203.0.113.5" {
		t.Fatalf("应取 X-Forwarded-For 最后一项，实际 %s", ip)
	}
	r.Header.Set("Ali-Real-Client-Ip", "198.51.100.3")
	if ip := srv.clientIP(r); ip != "198.51.100.3" {
		t.Fatalf("配置了真实地址请求头时应以它为准，实际 %s", ip)
	}
	r.Header.Set("Ali-Real-Client-Ip", "not-an-ip")
	if ip := srv.clientIP(r); ip != "203.0.113.5" {
		t.Fatalf("真实地址请求头不合法时应退回 X-Forwarded-For，实际 %s", ip)
	}
}

func TestDeviceLimit(t *testing.T) {
	srv, _ := New(Options{MaxDevicesPerUser: 3, Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	for i := 0; i < 3; i++ {
		if _, _, c := registerDevice(t, ts.URL, "alice", "alicepass", "pc"); c != 200 {
			t.Fatalf("第 %d 台设备登录失败: %d", i+1, c)
		}
	}
	if _, _, c := registerDevice(t, ts.URL, "alice", "alicepass", "pc"); c != http.StatusForbidden {
		t.Fatalf("超过设备上限应返回 403，实际 %d", c)
	}
	// 已有设备重新登录不受上限影响
	srv.mu.Lock()
	var k key.Public
	for kk := range srv.devices {
		k = kk
		break
	}
	srv.mu.Unlock()
	b, _ := json.Marshal(protocol.RegisterRequest{User: "alice", Password: "alicepass", Hostname: "pc", NodeKey: k})
	res, err := http.Post(ts.URL+"/api/register", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("已有设备重新登录应成功，实际 %d", res.StatusCode)
	}
	// 设备名不重复
	srv.mu.Lock()
	names := map[string]bool{}
	for _, d := range srv.devices {
		names[d.Name] = true
	}
	srv.mu.Unlock()
	if len(names) != 3 || !names["pc"] || !names["pc-2"] || !names["pc-3"] {
		t.Fatalf("设备名应自动编号: %v", names)
	}
}

func TestAuthStartPerSource(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	start := func(ip string) int {
		k, _ := key.NewPrivate()
		b, _ := json.Marshal(protocol.AuthStartRequest{NodeKey: k.Public(), Hostname: "x"})
		req, _ := http.NewRequest("POST", ts.URL+"/api/auth/start", bytes.NewReader(b))
		req.Header.Set("X-Forwarded-For", ip)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for i := 0; i < maxPendingPerIP; i++ {
		if c := start("203.0.113.1"); c != 200 {
			t.Fatalf("第 %d 个请求应成功: %d", i+1, c)
		}
	}
	if c := start("203.0.113.1"); c != 429 {
		t.Fatalf("同一来源超过上限应返回 429，实际 %d", c)
	}
	if c := start("198.51.100.1"); c != 200 {
		t.Fatalf("其他来源不受影响，实际 %d", c)
	}
}

func TestSessionsEndedOnPasswordReset(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("root", "rootpass", true)
	srv.CreateUser("bob", "bobpass1", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	admin1, admin2 := newAdminClient(t, ts.URL), newAdminClient(t, ts.URL)
	for _, a := range []*adminClient{admin1, admin2} {
		if c, _ := a.do("POST", "/admin/api/login", map[string]string{"user": "root", "password": "rootpass"}, true); c != 200 {
			t.Fatalf("管理员登录失败: %d", c)
		}
	}
	bob := newUserClient(t, ts.URL)
	if c := bob.do("POST", "/user/api/login", map[string]string{"user": "bob", "password": "bobpass1"}, nil); c != 200 {
		t.Fatalf("bob 登录失败: %d", c)
	}

	// 管理员重置 bob 的密码：bob 已登录的网页退出
	if c, _ := admin1.do("PATCH", "/admin/api/users/bob", map[string]any{"password": "newpass1"}, true); c != 204 {
		t.Fatalf("重置密码失败: %d", c)
	}
	if c := bob.do("GET", "/user/api/me", nil, nil); c != 401 {
		t.Fatalf("重置密码后 bob 的旧会话应失效，实际 %d", c)
	}

	// 管理员改自己的密码：当前会话保留，其他地方的管理后台会话退出
	if c, _ := admin1.do("POST", "/admin/api/me/password", map[string]string{"old": "rootpass", "new": "rootpass2"}, true); c != 204 {
		t.Fatalf("修改密码失败: %d", c)
	}
	if c, _ := admin1.do("GET", "/admin/api/me", nil, true); c != 200 {
		t.Fatalf("当前会话应保留，实际 %d", c)
	}
	if c, _ := admin2.do("GET", "/admin/api/me", nil, true); c != 401 {
		t.Fatalf("其他管理后台会话应失效，实际 %d", c)
	}

	// 删除账号后同名重建：旧 Cookie 不能登录新账号
	bob2 := newUserClient(t, ts.URL)
	bob2.do("POST", "/user/api/login", map[string]string{"user": "bob", "password": "newpass1"}, nil)
	admin1.do("DELETE", "/admin/api/users/bob", nil, true)
	srv.CreateUser("bob", "another1", false)
	if c := bob2.do("GET", "/user/api/me", nil, nil); c != 401 {
		t.Fatalf("删除账号后旧会话应失效，实际 %d", c)
	}
}

func TestAdminFlagOnlyBootstraps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	open := func() *Server {
		srv, err := New(Options{DataPath: path, AllowSignup: true, Admins: []string{"Boss"}, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	srv := open()
	ts := httptest.NewServer(srv)
	// 还没有管理员：名单中的名字注册即成为管理员；其他名字不会
	var out map[string]any
	newUserClient(t, ts.URL).do("POST", "/user/api/register", map[string]string{"user": "boss", "password": "bosspass"}, &out)
	if out["admin"] != true {
		t.Fatalf("首次部署时 -admin 指定的名字注册后应成为管理员: %v", out)
	}
	newUserClient(t, ts.URL).do("POST", "/user/api/register", map[string]string{"user": "eve", "password": "evepass1"}, &out)
	if out["admin"] == true {
		t.Fatal("名单以外的账号不应成为管理员")
	}
	// 管理员把自己之外的另一个管理员降权……这里模拟：新建管理员 ops，boss 被 ops 取消管理员身份
	srv.CreateUser("ops", "opspass1", true)
	ops := newAdminClient(t, ts.URL)
	ops.do("POST", "/admin/api/login", map[string]string{"user": "ops", "password": "opspass1"}, true)
	if c, _ := ops.do("PATCH", "/admin/api/users/boss", map[string]any{"admin": false}, true); c != 204 {
		t.Fatalf("取消管理员失败: %d", c)
	}
	ts.Close()
	srv.Close()

	// 重启后，已经有管理员，-admin 参数不再把 boss 改回管理员
	srv = open()
	defer srv.Close()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.users["boss"].Admin {
		t.Fatal("已有管理员时，-admin 参数不应在重启后重新提权")
	}
}

func TestPublicRoutesRejected(t *testing.T) {
	for _, allow := range []bool{false, true} {
		srv, _ := New(Options{AllowPublicRoutes: allow, Logf: t.Logf})
		srv.CreateUser("alice", "alicepass", false)
		ts := httptest.NewServer(srv)
		tok, _, _ := registerDevice(t, ts.URL, "alice", "alicepass", "hk")
		lan, pub := netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("8.8.8.0/24")
		report(t, ts.URL, tok, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Routes: []netip.Prefix{lan, pub}})
		srv.mu.Lock()
		var routes []netip.Prefix
		for _, d := range srv.devices {
			routes = d.Routes
		}
		srv.mu.Unlock()
		want := 1
		if allow {
			want = 2
		}
		if len(routes) != want {
			t.Fatalf("AllowPublicRoutes=%v 时申请的网段应为 %d 个，实际 %v", allow, want, routes)
		}
		ts.Close()
	}
	if !protocol.IsPrivateRoute(netip.MustParsePrefix("172.20.0.0/16")) || protocol.IsPrivateRoute(netip.MustParsePrefix("172.0.0.0/8")) ||
		protocol.IsPrivateRoute(netip.MustParsePrefix("10.0.0.0/7")) || !protocol.IsPrivateRoute(netip.MustParsePrefix("100.100.1.0/24")) {
		t.Fatal("IsPrivateRoute 判断错误")
	}
}

func TestPublicRoutesDroppedOnStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	registerDevice(t, ts.URL, "alice", "alicepass", "hk")
	ts.Close()
	// 模拟旧版本批准过的公网网段
	pub := netip.MustParsePrefix("8.8.8.0/24")
	srv.mu.Lock()
	for _, d := range srv.devices {
		d.Routes, d.ApprovedRoutes = []netip.Prefix{pub}, []netip.Prefix{pub}
	}
	srv.saveLocked()
	srv.mu.Unlock()
	srv.Close()

	srv = openTestServer(t, path)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, d := range srv.devices {
		if len(d.Routes) != 0 || len(d.ApprovedRoutes) != 0 {
			t.Fatalf("启动时应移除公网网段: %v %v", d.Routes, d.ApprovedRoutes)
		}
	}
}

func TestSaveFailureNotAcknowledged(t *testing.T) {
	srv := openTestServer(t, filepath.Join(t.TempDir(), "data.db"))
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.db.db.Close() // 模拟数据库不可写
	if _, _, c := registerDevice(t, ts.URL, "alice", "alicepass", "pc"); c != http.StatusServiceUnavailable {
		t.Fatalf("保存失败时不应把令牌交给设备，实际 %d", c)
	}
	srv.mu.Lock()
	n := len(srv.devices)
	srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("保存失败后不应留下设备记录，实际 %d 台", n)
	}
}
