package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// webUser 模拟用户在浏览器里登录用户面板。
func webUser(t *testing.T, base, user, pw string) func(method, path string, body any) int {
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	do := func(method, path string, body any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(b))
		req.Header.Set("X-MeshNet-User", "1")
		req.Header.Set("Content-Type", "application/json")
		res, err := hc.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := do("POST", "/user/api/login", map[string]string{"user": user, "password": pw}); code != 200 {
		t.Fatalf("网页登录失败: %d", code)
	}
	return do
}

// webJSON 以用户身份在网页上 GET 一个接口并解析结果。
func webJSON(t *testing.T, base, user, pw, path string, out any) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	b, _ := json.Marshal(map[string]string{"user": user, "password": pw})
	req, _ := http.NewRequest("POST", base+"/user/api/login", bytes.NewReader(b))
	req.Header.Set("X-MeshNet-User", "1")
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	req, _ = http.NewRequest("GET", base+path, nil)
	req.Header.Set("X-MeshNet-User", "1")
	if res, err = hc.Do(req); err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

// 客户端不带账号密码运行时走浏览器授权：用户在网页上批准后客户端拿到令牌。
func TestBrowserLogin(t *testing.T) {
	srv := newControl(t, t.Logf, "gina", "ginapass")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	web := webUser(t, ts.URL, "gina", "ginapass")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	run := func(approve bool) (*client.State, error) {
		o := &client.Options{
			StatePath: filepath.Join(t.TempDir(), "state.json"),
			ServerURL: ts.URL,
			Hostname:  "gina-laptop",
			Logf:      t.Logf,
			ShowAuth: func(url, code string) {
				t.Logf("授权网址 %s 授权码 %s", url, code)
				go func() {
					time.Sleep(300 * time.Millisecond) // 让客户端先轮询一次（未批准）
					if c := web("POST", "/user/api/authorize/"+code, map[string]bool{"approve": approve}); c != 204 {
						t.Errorf("批准/拒绝失败: %d", c)
					}
				}()
			},
		}
		return client.EnsureLogin(ctx, o)
	}

	st, err := run(true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Token == "" || st.User != "gina" {
		t.Fatalf("登录结果异常: user=%q token=%q", st.User, st.Token)
	}
	nm, err := client.FetchNetMap(ctx, st.Server, st.Token, 0)
	if err != nil || nm.Self.Name != "gina-laptop" {
		t.Fatalf("令牌不可用: %v %+v", err, nm)
	}

	if _, err := run(false); !errors.Is(err, client.ErrAuthDenied) {
		t.Fatalf("被拒绝时应返回 ErrAuthDenied，实际 %v", err)
	}
}

// 客户端不能注册账号：陌生用户名用密码登录会失败。
func TestClientCannotRegister(t *testing.T) {
	srv := newControl(t, t.Logf)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	o := &client.Options{
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		ServerURL: ts.URL, User: "newbie", Password: "newbiepass", Hostname: "x", Logf: t.Logf,
	}
	if _, err := client.EnsureLogin(context.Background(), o); err == nil {
		t.Fatal("陌生用户名不应能通过客户端登录")
	} else {
		t.Logf("预期的错误: %v", err)
	}
}

// 后台服务的本地接口：浏览器授权登录 → 连接 → 断开 → 重新连接 → 注销。
func TestBackendControl(t *testing.T) {
	srv := newControl(t, t.Logf, "hank", "hankpass", "ivy", "ivypass1")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	web := webUser(t, ts.URL, "hank", "hankpass")

	// 同账号的另一台设备
	peer := newNode(t, ts.URL, "hank", "hankpass", "hank-desktop", t.Logf)
	peer.start()
	defer peer.stop()

	sockDir, err := os.MkdirTemp("/tmp", "mn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	n := newNode(t, ts.URL, "", "", "hank-laptop", t.Logf)
	n.opts.ServerURL = ""
	n.opts.LocalAPI = filepath.Join(sockDir, "b.sock")
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上本地接口走 TCP + 令牌文件，这里不测")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	backend := client.NewBackend(n.opts)
	go func() { done <- backend.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	lc := &client.LocalClient{Addr: n.opts.LocalAPI}
	waitState := func(want string) *client.Status {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			st, err := lc.Status(context.Background())
			if err == nil && st.State == want {
				return st
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待状态 %s 超时，当前 %+v %v", want, st, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitState("needs_login")
	if err := lc.Up(context.Background()); err == nil {
		t.Fatal("未登录时 up 应失败")
	}

	// 浏览器授权
	ap, err := lc.Login(context.Background(), ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	st := waitState("logging_in")
	if st.AuthCode != ap.Code || st.AuthURL != ap.URL {
		t.Fatalf("状态中的授权信息不一致: %+v", st)
	}
	if c := web("POST", "/user/api/authorize/"+ap.Code, map[string]bool{"approve": true}); c != 204 {
		t.Fatalf("批准失败: %d", c)
	}
	st = waitState("running")
	if st.User != "hank" || st.Self.Name != "hank-laptop" {
		t.Fatalf("登录后状态异常: %+v", st)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(st.Peers) == 0 || !st.Peers[0].Online {
		if time.Now().After(deadline) {
			t.Fatalf("没有看到在线的 hank-desktop: %+v", st.Peers)
		}
		time.Sleep(100 * time.Millisecond)
		st, _ = lc.Status(context.Background())
	}

	// 断开 → 重新连接
	if err := lc.Down(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitState("stopped")
	if err := lc.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitState("running")

	// 宿主通知网络变化（Android）：多次、并发调用都安全，连接随即恢复
	for range 5 {
		go backend.NetworkChanged()
	}
	time.Sleep(time.Second)
	st = waitState("running")
	waitPeerOnline := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			st, _ := lc.Status(context.Background())
			if st != nil && len(st.Peers) > 0 && st.Peers[0].Online {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("网络变化后没有恢复: %+v", st)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitPeerOnline()

	// 在网页上移除本设备：客户端很快回到未登录状态，并说明原因
	var devs []struct{ ID, Name string }
	webJSON(t, ts.URL, "hank", "hankpass", "/user/api/devices", &devs)
	removed := time.Now()
	for _, d := range devs {
		if d.Name == "hank-laptop" {
			if c := web("DELETE", "/user/api/devices/"+d.ID, nil); c != 204 {
				t.Fatalf("移除设备失败: %d", c)
			}
		}
	}
	st = waitState("needs_login")
	if !strings.Contains(st.Error, "移除") {
		t.Fatalf("移除后的错误信息: %q", st.Error)
	}
	t.Logf("网页移除后 %v 回到未登录", time.Since(removed).Round(time.Millisecond))

	// 重新登录
	ap, err = lc.Login(context.Background(), ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	waitState("logging_in")
	if c := web("POST", "/user/api/authorize/"+ap.Code, map[string]bool{"approve": true}); c != 204 {
		t.Fatalf("批准失败: %d", c)
	}
	if st = waitState("running"); st.Error != "" {
		t.Fatalf("重新登录后仍有错误: %q", st.Error)
	}

	// 注销：服务器上设备被移除
	if err := lc.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitState("needs_login")
	pst := peer.waitFor("hank-laptop 被移除", func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == "hank-laptop" {
				return false
			}
		}
		return true
	})
	_ = pst
}
