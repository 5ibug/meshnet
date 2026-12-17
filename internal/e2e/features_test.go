package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// adminPost 以管理员身份登录后台并 POST 一个接口，返回状态码。
func adminPost(t *testing.T, base, user, password, path string, body any) int {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path string, body any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MeshNet-Admin", "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post("/admin/api/login", map[string]string{"user": user, "password": password}); code != 200 {
		t.Fatalf("管理员登录失败: %d", code)
	}
	return post(path, body)
}

// TestPingMessagesRenumber 覆盖 0.7.0 的客户端功能：延迟检测、消息中心（强制公告只弹一次）、
// 连接状态（B → C）以及修改账号网段后客户端自动换用新的虚拟 IP。
func TestPingMessagesRenumber(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上本地接口走 TCP + 令牌文件，这里不测")
	}
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "lee", "leepass1")
	if err := srv.CreateUser("boss", "bosspass1", true); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	sockDir, err := os.MkdirTemp("/tmp", "mn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)

	a := newNode(t, ts.URL, "lee", "leepass1", "lee-nas", logf)
	a.opts.LocalAPI = filepath.Join(sockDir, "a.sock")
	b := newNode(t, ts.URL, "lee", "leepass1", "lee-laptop", logf)
	b.opts.LocalAPI = filepath.Join(sockDir, "b.sock")
	b.opts.MachineID = "laptop-hardware-id"
	a.start()
	defer a.stop()
	b.start()
	defer b.stop()
	lc := &client.LocalClient{Addr: b.opts.LocalAPI}
	ctx := context.Background()

	waitStatus := func(desc string, cond func(*client.Status) bool) *client.Status {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			st, err := lc.Status(ctx)
			if err == nil && cond(st) {
				return st
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待超时: %s（%+v %v）", desc, st, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	nasOnline := func(st *client.Status) bool {
		for _, p := range st.Peers {
			if p.Name == "lee-nas" && p.Online {
				return true
			}
		}
		return false
	}
	st := waitStatus("lee-nas 上线", func(st *client.Status) bool { return st.State == "running" && nasOnline(st) })
	if st.FeedbackURL != protocol.FeedbackURL {
		t.Fatalf("问题反馈地址 = %q", st.FeedbackURL)
	}

	// 1. 延迟检测：对端在引擎里回应探测包
	res, err := lc.Ping(ctx, "lee-nas", 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ping: %+v", res)
	if res.Sent != 3 || res.Recv == 0 || res.Path != "relay" || res.AvgMs <= 0 {
		t.Fatalf("延迟检测结果异常: %+v", res)
	}
	if _, err := lc.Ping(ctx, "no-such-device", 1); err == nil {
		t.Fatal("检测不存在的设备应失败")
	}

	// 2. 消息中心：强制公告弹出一次，标记已读后不再出现
	if c := adminPost(t, ts.URL, "boss", "bosspass1", "/admin/api/messages",
		map[string]string{"kind": protocol.MessagePopup, "title": "维护通知", "body": "今晚升级"}); c != http.StatusCreated {
		t.Fatalf("发布公告失败: %d", c)
	}
	if c := adminPost(t, ts.URL, "boss", "bosspass1", "/admin/api/messages",
		map[string]string{"kind": protocol.MessageNotice, "title": "新功能", "body": "延迟检测"}); c != http.StatusCreated {
		t.Fatalf("发布消息失败: %d", c)
	}
	msgs, err := lc.Messages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs.Messages) != 2 || msgs.Unread != 2 || msgs.Messages[0].Title != "新功能" {
		t.Fatalf("公告列表异常: %+v", msgs)
	}
	st = waitStatus("状态中出现待弹出的公告", func(st *client.Status) bool { return len(st.Popups) == 1 })
	if st.Unread != 2 || st.Popups[0].Title != "维护通知" {
		t.Fatalf("状态中的公告异常: unread=%d popups=%+v", st.Unread, st.Popups)
	}
	if msgs, err = lc.MarkRead(ctx, []int64{st.Popups[0].ID}); err != nil {
		t.Fatal(err)
	}
	if msgs.Unread != 1 {
		t.Fatalf("标记已读后未读数 = %d", msgs.Unread)
	}
	if st, _ = lc.Status(ctx); len(st.Popups) != 0 || st.Unread != 1 {
		t.Fatalf("标记已读后状态异常: unread=%d popups=%+v", st.Unread, st.Popups)
	}

	// 3. 连接状态：两台设备都上报了到对方的连接
	var links *protocol.LinksResponse
	waitCond(t, "两台设备的连接都已上报", func() bool {
		links, err = lc.Links(ctx)
		return err == nil && len(links.Devices) == 2 && len(links.Links) == 2
	})
	for _, l := range links.Links {
		if l.Direct || l.From == l.To {
			t.Fatalf("连接状态异常: %+v", l)
		}
	}

	// 4. 修改账号网段：两台设备自动换用新网段中的地址，之后仍然互通
	web := webUser(t, ts.URL, "lee", "leepass1")
	if c := web("PUT", "/user/api/network", map[string]string{"prefix": "10.77.0.0/16"}); c != 200 {
		t.Fatalf("修改网段失败: %d", c)
	}
	newPrefix := netip.MustParsePrefix("10.77.0.0/16")
	st = waitStatus("本机换用新网段", func(st *client.Status) bool {
		return st.State == "running" && newPrefix.Contains(st.Self.IP) && st.Prefix == newPrefix && nasOnline(st)
	})
	var nasIP netip.Addr
	for _, p := range st.Peers {
		if p.Name == "lee-nas" {
			nasIP = p.IP
		}
	}
	if !newPrefix.Contains(nasIP) {
		t.Fatalf("对端没有换用新网段: %v", nasIP)
	}
	waitCond(t, "换网段后延迟检测成功", func() bool {
		res, err = lc.Ping(ctx, nasIP.String(), 2)
		return err == nil && res.Recv > 0
	})
}
