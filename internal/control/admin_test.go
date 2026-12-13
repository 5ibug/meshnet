package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

type adminClient struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newAdminClient(t *testing.T, base string) *adminClient {
	jar, _ := cookiejar.New(nil)
	return &adminClient{t: t, base: base, c: &http.Client{Jar: jar}}
}

// do 发送请求；withHeader 为 false 时模拟缺少防跨站请求头的请求。
func (a *adminClient) do(method, path string, body any, withHeader bool) (int, map[string]any) {
	a.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if withHeader {
		req.Header.Set(adminHeader, "1")
	}
	res, err := a.c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func registerDevice(t *testing.T, base, user, pw, host string) (token string, self protocol.Node, code int) {
	t.Helper()
	k, _ := key.NewPrivate()
	b, _ := json.Marshal(protocol.RegisterRequest{User: user, Password: pw, Hostname: host, OS: "linux", NodeKey: k.Public()})
	res, err := http.Post(base+"/api/register", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var r protocol.RegisterResponse
	json.NewDecoder(res.Body).Decode(&r)
	return r.Token, r.Self, res.StatusCode
}

func netmapStatus(t *testing.T, base, token string) int {
	req, _ := http.NewRequest("GET", base+"/api/netmap?since=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestAdmin(t *testing.T) {
	srv, err := New(Options{AllowSignup: true, Admins: []string{"boss"}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 客户端不能注册账号：即使开放注册，陌生用户名也会被拒绝并提示去网页注册
	if _, _, code := registerDevice(t, ts.URL, "boss", "bosspass", "boss-mac"); code != 401 {
		t.Fatalf("客户端不应能注册账号，实际 %d", code)
	}
	srv.CreateUser("boss", "bosspass", false) // 启动参数 Admins 只对已存在的账号生效
	srv.CreateUser("alice", "alicepass", false)
	srv.mu.Lock()
	srv.users["boss"].Admin = true
	srv.mu.Unlock()
	if _, _, code := registerDevice(t, ts.URL, "boss", "bosspass", "boss-mac"); code != 200 {
		t.Fatalf("boss 注册失败: %d", code)
	}
	aliceTok, aliceDev, code := registerDevice(t, ts.URL, "alice", "alicepass", "小明的电脑")
	if code != 200 {
		t.Fatalf("alice 注册失败: %d", code)
	}
	if aliceDev.Name != "小明的电脑" {
		t.Fatalf("中文设备名应保留，实际 %q", aliceDev.Name)
	}

	// 网页可访问，并带有安全响应头
	res, err := http.Get(ts.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("管理页面异常: %d %q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
	}

	a := newAdminClient(t, ts.URL)
	// 未登录
	if code, _ := a.do("GET", "/admin/api/overview", nil, true); code != 401 {
		t.Fatalf("未登录应返回 401，实际 %d", code)
	}
	// 缺少防跨站请求头的登录被拒绝
	if code, _ := a.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, false); code != 403 {
		t.Fatalf("缺少请求头应返回 403，实际 %d", code)
	}
	// 非管理员不能登录
	if code, _ := a.do("POST", "/admin/api/login", map[string]string{"user": "alice", "password": "alicepass"}, true); code != 403 {
		t.Fatalf("非管理员登录应返回 403，实际 %d", code)
	}
	// 管理员登录
	if code, body := a.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true); code != 200 {
		t.Fatalf("管理员登录失败: %d %v", code, body)
	}

	// 概览
	code, ov := a.do("GET", "/admin/api/overview", nil, true)
	if code != 200 || ov["users"].(float64) != 2 || ov["devices"].(float64) != 2 {
		t.Fatalf("概览数据异常: %d %v", code, ov)
	}

	// 已登录但修改请求缺少请求头 → 拒绝
	if code, _ := a.do("PUT", "/admin/api/settings", map[string]bool{"allow_signup": false}, false); code != 403 {
		t.Fatalf("缺少请求头的修改应返回 403，实际 %d", code)
	}
	// 关闭开放注册 → 新用户名无法注册
	if code, _ := a.do("PUT", "/admin/api/settings", map[string]bool{"allow_signup": false}, true); code != 200 {
		t.Fatalf("修改设置失败: %d", code)
	}
	if _, _, code := registerDevice(t, ts.URL, "stranger", "whatever1", "x"); code != 401 {
		t.Fatalf("关闭注册后陌生用户应被拒绝，实际 %d", code)
	}

	// 管理员创建账号，新账号可以登录客户端
	if code, _ := a.do("POST", "/admin/api/users", map[string]any{"name": "bob", "password": "bobpass1"}, true); code != 201 {
		t.Fatalf("创建账号失败: %d", code)
	}
	if code, _ := a.do("POST", "/admin/api/users", map[string]any{"name": "bob", "password": "bobpass1"}, true); code != 409 {
		t.Fatalf("重复用户名应返回 409，实际 %d", code)
	}
	if _, _, code := registerDevice(t, ts.URL, "bob", "bobpass1", "bob-pc"); code != 200 {
		t.Fatalf("管理员创建的账号无法登录: %d", code)
	}

	// 重命名设备
	if code, body := a.do("PATCH", "/admin/api/devices/"+aliceDev.ID, map[string]string{"name": "Alice 的 MacBook"}, true); code != 200 || body["name"] != "alice-的-macbook" {
		t.Fatalf("重命名失败: %d %v", code, body)
	}

	// 停用 alice → 她的设备令牌立即失效；启用后恢复
	if code, _ := a.do("PATCH", "/admin/api/users/alice", map[string]bool{"disabled": true}, true); code != 204 {
		t.Fatalf("停用失败: %d", code)
	}
	if code := netmapStatus(t, ts.URL, aliceTok); code != 401 {
		t.Fatalf("停用后设备应无法访问，实际 %d", code)
	}
	if _, _, code := registerDevice(t, ts.URL, "alice", "alicepass", "again"); code != 403 {
		t.Fatalf("停用后应无法登录，实际 %d", code)
	}
	a.do("PATCH", "/admin/api/users/alice", map[string]bool{"disabled": false}, true)
	if code := netmapStatus(t, ts.URL, aliceTok); code != 200 {
		t.Fatalf("启用后设备应恢复，实际 %d", code)
	}

	// 不能停用或删除自己
	if code, _ := a.do("PATCH", "/admin/api/users/boss", map[string]bool{"disabled": true}, true); code != 400 {
		t.Fatalf("停用自己应被拒绝，实际 %d", code)
	}
	if code, _ := a.do("DELETE", "/admin/api/users/boss", nil, true); code != 400 {
		t.Fatalf("删除自己应被拒绝，实际 %d", code)
	}

	// 重置密码
	if code, _ := a.do("PATCH", "/admin/api/users/bob", map[string]string{"password": "newpass1"}, true); code != 204 {
		t.Fatalf("重置密码失败: %d", code)
	}
	if _, _, code := registerDevice(t, ts.URL, "bob", "bobpass1", "bob2"); code != 401 {
		t.Fatalf("旧密码应失效，实际 %d", code)
	}

	// 删除 alice → 账号和设备一并删除
	if code, _ := a.do("DELETE", "/admin/api/users/alice", nil, true); code != 204 {
		t.Fatalf("删除账号失败: %d", code)
	}
	if code := netmapStatus(t, ts.URL, aliceTok); code != 401 {
		t.Fatalf("删除后设备应失效，实际 %d", code)
	}
	code, ov = a.do("GET", "/admin/api/overview", nil, true)
	if ov["users"].(float64) != 2 || len(ov["events"].([]any)) == 0 {
		t.Fatalf("删除后概览异常: %v", ov)
	}

	// 退出后会话失效
	a.do("POST", "/admin/api/logout", nil, true)
	if code, _ := a.do("GET", "/admin/api/me", nil, true); code != 401 {
		t.Fatalf("退出后应返回 401，实际 %d", code)
	}

	// 连续输错密码后锁定（即使之后输入正确密码）
	b := newAdminClient(t, ts.URL)
	for i := 0; i < maxLoginFails; i++ {
		b.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "wrong"}, true)
	}
	if code, _ := b.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true); code != 429 {
		t.Fatalf("多次输错后应锁定，实际 %d", code)
	}
}

// 概览里的设备对：两端都在线才计入，任一方报告直连即算直连（与网页拓扑图规则一致）。
func TestOverviewLinkPairs(t *testing.T) {
	srv, err := New(Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.CreateUser("boss", "bosspass", true)
	tok := map[string]string{}
	node := map[string]protocol.Node{}
	for _, n := range []string{"a", "b", "c", "d"} {
		tk, self, code := registerDevice(t, ts.URL, "boss", "bosspass", n)
		if code != 200 {
			t.Fatalf("注册 %s 失败: %d", n, code)
		}
		tok[n], node[n] = tk, self
	}
	srv.mu.Lock()
	for _, n := range []string{"a", "b", "c"} { // d 离线
		srv.online[node[n].NodeKey] = true
	}
	srv.mu.Unlock()
	peer := func(n string, direct bool) protocol.PeerStatus {
		return protocol.PeerStatus{NodeKey: node[n].NodeKey, Direct: direct}
	}
	// a 认为与 b 经中继、b 认为与 a 直连 → 直连；b–c 经中继；a–d 因 d 离线不计入
	report(t, ts.URL, tok["a"], protocol.ReportRequest{Peers: []protocol.PeerStatus{peer("b", false), peer("d", true)}})
	report(t, ts.URL, tok["b"], protocol.ReportRequest{Peers: []protocol.PeerStatus{peer("a", true), peer("c", false)}})

	a := newAdminClient(t, ts.URL)
	if code, _ := a.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true); code != 200 {
		t.Fatalf("登录失败: %d", code)
	}
	_, ov := a.do("GET", "/admin/api/overview", nil, true)
	if ov["online"] != 3.0 || ov["direct_links"] != 1.0 || ov["relay_links"] != 1.0 {
		t.Fatalf("设备对统计异常: online=%v direct=%v relay=%v", ov["online"], ov["direct_links"], ov["relay_links"])
	}
}
