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

type userClient struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newUserClient(t *testing.T, base string) *userClient {
	jar, _ := cookiejar.New(nil)
	return &userClient{t: t, base: base, c: &http.Client{Jar: jar}}
}

func (u *userClient) do(method, path string, body any, out any) int {
	u.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, u.base+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(userHeader, "1")
	res, err := u.c.Do(req)
	if err != nil {
		u.t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

func postJSON(t *testing.T, url string, body, out any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	res, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

func TestUserPanel(t *testing.T) {
	srv, err := New(Options{AllowSignup: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 页面：/user/ 与 /user/authorize 都返回网页，公共样式从 shared 目录提供
	for _, p := range []string{
		"/", "/assets/base.css", "/assets/mark.svg", "/assets/icons.svg", "/assets/network.svg",
		"/assets/home.css", "/assets/home.js",
		"/user/", "/user/authorize", "/user/app.css", "/user/common.js", "/user/user.js",
		"/admin/", "/admin/app.css", "/admin/common.js", "/admin/app.js",
	} {
		res, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s 返回 %d", p, res.StatusCode)
		}
	}

	alice := newUserClient(t, ts.URL)
	// 未登录
	if code := alice.do("GET", "/user/api/devices", nil, nil); code != 401 {
		t.Fatalf("未登录应返回 401，实际 %d", code)
	}
	// 注册（自动登录）
	if code := alice.do("POST", "/user/api/register", map[string]string{"user": "Alice", "password": "alicepass"}, nil); code != 201 {
		t.Fatalf("注册失败: %d", code)
	}
	var me map[string]any
	if code := alice.do("GET", "/user/api/me", nil, &me); code != 200 || me["user"] != "alice" {
		t.Fatalf("me 异常: %d %v", code, me)
	}
	if code := alice.do("POST", "/user/api/register", map[string]string{"user": "alice", "password": "another1"}, nil); code != 409 {
		t.Fatalf("重复注册应返回 409，实际 %d", code)
	}

	// 注册后客户端可以用密码登录
	aliceTok, aliceDev, code := registerDevice(t, ts.URL, "alice", "alicepass", "alice-pc")
	if code != 200 {
		t.Fatalf("客户端登录失败: %d", code)
	}

	// 浏览器授权：设备发起 → 等待 → 用户批准 → 设备取回令牌
	k, _ := key.NewPrivate()
	var start protocol.AuthStartResponse
	if code := postJSON(t, ts.URL+"/api/auth/start", protocol.AuthStartRequest{Hostname: "alice-mac", OS: "darwin", NodeKey: k.Public()}, &start); code != 200 {
		t.Fatalf("发起授权失败: %d", code)
	}
	if len(start.Code) != 9 || !strings.HasPrefix(start.URL, ts.URL+"/user/authorize?code=") {
		t.Fatalf("授权信息异常: %+v", start)
	}
	poll := func(nk key.Public, code string) (int, protocol.RegisterResponse) {
		var r protocol.RegisterResponse
		c := postJSON(t, ts.URL+"/api/auth/poll", protocol.AuthPollRequest{Code: code, NodeKey: nk}, &r)
		return c, r
	}
	if c, _ := poll(k.Public(), start.Code); c != 202 {
		t.Fatalf("批准前应返回 202，实际 %d", c)
	}
	// 其他设备拿着授权码也取不到结果
	other, _ := key.NewPrivate()
	if c, _ := poll(other.Public(), start.Code); c != 410 {
		t.Fatalf("公钥不符应返回 410，实际 %d", c)
	}
	var info authInfo
	lower := strings.ToLower(strings.ReplaceAll(start.Code, "-", ""))
	if code := alice.do("GET", "/user/api/authorize/"+lower, nil, &info); code != 200 || info.Hostname != "alice-mac" || info.Existing {
		t.Fatalf("查看授权请求异常: %d %+v", code, info)
	}
	if code := alice.do("POST", "/user/api/authorize/"+start.Code, map[string]bool{"approve": true}, nil); code != 204 {
		t.Fatalf("批准失败: %d", code)
	}
	c, reg := poll(k.Public(), start.Code)
	if c != 200 || reg.Token == "" || reg.Self.Name != "alice-mac" {
		t.Fatalf("批准后应取回令牌: %d %+v", c, reg)
	}
	if code := netmapStatus(t, ts.URL, reg.Token); code != 200 {
		t.Fatalf("授权得到的令牌无效: %d", code)
	}
	if c, _ := poll(k.Public(), start.Code); c != 410 {
		t.Fatalf("授权码只能使用一次，实际 %d", c)
	}

	// 拒绝
	k2, _ := key.NewPrivate()
	postJSON(t, ts.URL+"/api/auth/start", protocol.AuthStartRequest{Hostname: "evil", NodeKey: k2.Public()}, &start)
	alice.do("POST", "/user/api/authorize/"+start.Code, map[string]bool{"approve": false}, nil)
	if c, _ := poll(k2.Public(), start.Code); c != 403 {
		t.Fatalf("被拒绝应返回 403，实际 %d", c)
	}

	// 设备列表只包含自己的设备
	bob := newUserClient(t, ts.URL)
	bob.do("POST", "/user/api/register", map[string]string{"user": "bob", "password": "bobpass1"}, nil)
	registerDevice(t, ts.URL, "bob", "bobpass1", "bob-pc")
	var devs []adminDevice
	if code := alice.do("GET", "/user/api/devices", nil, &devs); code != 200 || len(devs) != 2 {
		t.Fatalf("alice 应有 2 台设备: %d %+v", code, devs)
	}
	// bob 不能修改或删除 alice 的设备
	if code := bob.do("PATCH", "/user/api/devices/"+aliceDev.ID, map[string]string{"name": "x"}, nil); code != 404 {
		t.Fatalf("修改他人设备应返回 404，实际 %d", code)
	}
	if code := bob.do("DELETE", "/user/api/devices/"+aliceDev.ID, nil, nil); code != 404 {
		t.Fatalf("删除他人设备应返回 404，实际 %d", code)
	}
	// bob 也不能批准一个已登录 alice 账号的设备（防止抢走设备）
	postJSON(t, ts.URL+"/api/auth/start", protocol.AuthStartRequest{Hostname: "alice-mac", NodeKey: k.Public()}, &start)
	if code := bob.do("GET", "/user/api/authorize/"+start.Code, nil, nil); code != 403 {
		t.Fatalf("批准他人账号下的设备应返回 403，实际 %d", code)
	}
	// alice 重命名、删除自己的设备
	var rn map[string]string
	if code := alice.do("PATCH", "/user/api/devices/"+aliceDev.ID, map[string]string{"name": "My PC"}, &rn); code != 200 || rn["name"] != "my-pc" {
		t.Fatalf("重命名失败: %d %v", code, rn)
	}
	if code := alice.do("DELETE", "/user/api/devices/"+aliceDev.ID, nil, nil); code != 204 {
		t.Fatalf("删除设备失败: %d", code)
	}
	if code := netmapStatus(t, ts.URL, aliceTok); code != 401 {
		t.Fatalf("删除后设备令牌应失效，实际 %d", code)
	}

	// 修改密码：其他浏览器会话失效，当前会话保留
	alice2 := newUserClient(t, ts.URL)
	alice2.do("POST", "/user/api/login", map[string]string{"user": "alice", "password": "alicepass"}, nil)
	if code := alice.do("POST", "/user/api/me/password", map[string]string{"old": "wrong", "new": "newpass1"}, nil); code != 400 {
		t.Fatalf("旧密码错误应返回 400，实际 %d", code)
	}
	if code := alice.do("POST", "/user/api/me/password", map[string]string{"old": "alicepass", "new": "newpass1"}, nil); code != 204 {
		t.Fatalf("修改密码失败: %d", code)
	}
	if code := alice.do("GET", "/user/api/me", nil, nil); code != 200 {
		t.Fatalf("当前会话应保留，实际 %d", code)
	}
	if code := alice2.do("GET", "/user/api/me", nil, nil); code != 401 {
		t.Fatalf("其他会话应失效，实际 %d", code)
	}

	// 退出
	alice.do("POST", "/user/api/logout", nil, nil)
	if code := alice.do("GET", "/user/api/me", nil, nil); code != 401 {
		t.Fatalf("退出后应返回 401，实际 %d", code)
	}

	// 缺少防跨站请求头
	req, _ := http.NewRequest("POST", ts.URL+"/user/api/login", strings.NewReader(`{"user":"bob","password":"bobpass1"}`))
	res, _ := http.DefaultClient.Do(req)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("缺少请求头应返回 403，实际 %d", res.StatusCode)
	}

	// 关闭注册后网页也不能注册
	srv.mu.Lock()
	srv.allowSignup = false
	srv.mu.Unlock()
	if code := newUserClient(t, ts.URL).do("POST", "/user/api/register", map[string]string{"user": "carol", "password": "carolpass"}, nil); code != 403 {
		t.Fatalf("关闭注册后应返回 403，实际 %d", code)
	}
}

func TestSignupRateLimit(t *testing.T) {
	srv, _ := New(Options{AllowSignup: true, Logf: t.Logf})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	last := 0
	for i := 0; i <= signupPerHour; i++ {
		last = newUserClient(t, ts.URL).do("POST", "/user/api/register", map[string]string{"user": "u" + string(rune('a'+i)), "password": "password"}, nil)
	}
	if last != 429 {
		t.Fatalf("超过注册频率限制应返回 429，实际 %d", last)
	}
}

func TestNormalizeCode(t *testing.T) {
	for in, want := range map[string]string{"abcd-efgh": "ABCD-EFGH", "ABCDEFGH": "ABCD-EFGH", " abcd efgh ": "ABCD-EFGH", "x": "X"} {
		if got := normalizeCode(in); got != want {
			t.Errorf("normalizeCode(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 经 CDN 以 HTTP 回源时，用 PublicURL 生成网址，会话 Cookie 带 Secure。
func TestPublicURL(t *testing.T) {
	srv, _ := New(Options{AllowSignup: true, PublicURL: "https://mesh.example.com/", Logf: t.Logf})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	k, _ := key.NewPrivate()
	var start protocol.AuthStartResponse
	postJSON(t, ts.URL+"/api/auth/start", protocol.AuthStartRequest{Hostname: "x", NodeKey: k.Public()}, &start)
	if !strings.HasPrefix(start.URL, "https://mesh.example.com/user/authorize?code=") {
		t.Fatalf("授权网址应使用 PublicURL: %s", start.URL)
	}
	b, _ := json.Marshal(map[string]string{"user": "zed", "password": "zedpass1"})
	req, _ := http.NewRequest("POST", ts.URL+"/user/api/register", bytes.NewReader(b))
	req.Header.Set(userHeader, "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if cs := res.Cookies(); len(cs) != 1 || !cs[0].Secure {
		t.Fatalf("会话 Cookie 应带 Secure: %+v", cs)
	}
}
