package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relaynode"
)

// registerMachine 以指定的机器标识登录一台新设备，返回令牌和设备信息。
func registerMachine(t *testing.T, base, user, pw, host, machine string) (string, protocol.Node) {
	t.Helper()
	k, _ := key.NewPrivate()
	b, _ := json.Marshal(protocol.RegisterRequest{User: user, Password: pw, Hostname: host, OS: "linux", NodeKey: k.Public(), MachineID: machine})
	res, err := http.Post(base+"/api/register", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var r protocol.RegisterResponse
	json.NewDecoder(res.Body).Decode(&r)
	if res.StatusCode != 200 {
		t.Fatalf("登录失败: %d", res.StatusCode)
	}
	return r.Token, r.Self
}

func bearer(t *testing.T, method, url, token string, body, out any) int {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

func TestUserNetworkPrefix(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	srv.CreateUser("bob", "bobpass1", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	tokA, a := registerMachine(t, ts.URL, "alice", "alicepass", "a", "")
	_, b := registerMachine(t, ts.URL, "alice", "alicepass", "b", "")
	tokBob, _ := registerMachine(t, ts.URL, "bob", "bobpass1", "x", "")
	if a.IP.String() != "10.88.0.1" || b.IP.String() != "10.88.0.2" {
		t.Fatalf("默认网段分配错误: %v %v", a.IP, b.IP)
	}

	alice := newUserClient(t, ts.URL)
	alice.do("POST", "/user/api/login", map[string]string{"user": "alice", "password": "alicepass"}, nil)
	var info map[string]any
	alice.do("GET", "/user/api/network", nil, &info)
	if info["prefix"] != "10.88.0.0/16" || info["custom"] != false {
		t.Fatalf("默认网段信息错误: %v", info)
	}
	for _, bad := range []string{"8.8.0.0/16", "10.0.0.0/8", "10.66.0.1/16", "10.66.0.0/25", "abc"} {
		if c := alice.do("PUT", "/user/api/network", map[string]string{"prefix": bad}, nil); c != 400 {
			t.Fatalf("应拒绝网段 %s，实际 %d", bad, c)
		}
	}
	if c := alice.do("PUT", "/user/api/network", map[string]string{"prefix": "192.168.200.0/24"}, &info); c != 200 {
		t.Fatalf("修改网段失败: %d %v", c, info)
	}
	nm := fetchNetMap(t, ts.URL, tokA)
	if nm.Prefix.String() != "192.168.200.0/24" || nm.Self.IP.String() != "192.168.200.1" {
		t.Fatalf("网络地图应换成新网段并保留序号: %v %v", nm.Prefix, nm.Self.IP)
	}
	if len(nm.Peers) != 1 || nm.Peers[0].IP.String() != "192.168.200.2" {
		t.Fatalf("对端也应重新编号: %+v", nm.Peers)
	}
	if _, c := registerMachine(t, ts.URL, "alice", "alicepass", "c", ""); c.IP.String() != "192.168.200.3" {
		t.Fatalf("新设备应从新网段分配: %v", c.IP)
	}
	// 其他账号不受影响
	if nm := fetchNetMap(t, ts.URL, tokBob); nm.Prefix.String() != "10.88.0.0/16" || nm.Self.IP.String() != "10.88.0.1" {
		t.Fatalf("其他账号的网段不应改变: %v %v", nm.Prefix, nm.Self.IP)
	}

	// 与本账号转发的局域网重叠时拒绝
	report(t, ts.URL, tokA, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Routes: []netip.Prefix{netip.MustParsePrefix("10.70.0.0/24")}})
	if c := alice.do("PUT", "/user/api/network", map[string]string{"prefix": "10.70.0.0/16"}, nil); c != 409 {
		t.Fatalf("与子网路由重叠应拒绝，实际 %d", c)
	}
	// 恢复默认
	if c := alice.do("PUT", "/user/api/network", map[string]string{"prefix": ""}, &info); c != 200 || info["custom"] != false {
		t.Fatalf("恢复默认网段失败: %d %v", c, info)
	}
	if nm := fetchNetMap(t, ts.URL, tokA); nm.Self.IP.String() != "10.88.0.1" {
		t.Fatalf("恢复默认后地址应回到默认网段: %v", nm.Self.IP)
	}
}

func TestUserPrefixPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	srv.CreateUser("alice", "alicepass", false)
	srv.mu.Lock()
	srv.users["alice"].Prefix = netip.MustParsePrefix("10.66.0.0/16")
	srv.saveLocked()
	srv.mu.Unlock()
	srv.Close()
	srv = openTestServer(t, path)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if got := srv.prefixLocked("alice"); got.String() != "10.66.0.0/16" {
		t.Fatalf("自定义网段应保存在数据库中: %v", got)
	}
}

func TestUserRelays(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("boss", "bosspass", true)
	srv.CreateUser("alice", "alicepass", false)
	srv.CreateUser("bob", "bobpass1", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	tokA, _ := registerMachine(t, ts.URL, "alice", "alicepass", "a", "")
	tokB, bobDev := registerMachine(t, ts.URL, "bob", "bobpass1", "b", "")

	ctx := context.Background()
	heartbeat := func(cfg relaynode.Config) *protocol.RelayHeartbeatResponse {
		c, resp := rawHeartbeat(t, ts.URL, cfg)
		if c != 200 {
			t.Fatalf("心跳失败: %d", c)
		}
		return resp
	}

	// 公共节点（管理员添加）
	admin := newAdminClient(t, ts.URL)
	admin.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true)
	_, out := admin.do("POST", "/admin/api/relays", map[string]any{"code": "hk", "name": "香港", "url": "http://127.0.0.1:1"}, true)
	pubCfg, err := relaynode.Join(ctx, ts.URL, out["token"].(string), "hk", "test")
	if err != nil {
		t.Fatal(err)
	}
	if r := heartbeat(pubCfg); r.User != "" {
		t.Fatalf("公共节点不应限制账号: %q", r.User)
	}

	// alice 自建节点
	alice := newUserClient(t, ts.URL)
	alice.do("POST", "/user/api/login", map[string]string{"user": "alice", "password": "alicepass"}, nil)
	var join struct {
		Relay   userRelay `json:"relay"`
		Command string    `json:"command"`
	}
	if c := alice.do("POST", "/user/api/relays", map[string]any{"name": "家里", "url": "http://127.0.0.1:2"}, &join); c != 200 {
		t.Fatalf("添加自建节点失败: %d", c)
	}
	if !strings.Contains(join.Command, ts.URL+"/relay/install.sh") || !strings.Contains(join.Command, "--join ") {
		t.Fatalf("加入命令不对: %q", join.Command)
	}
	token := join.Command[strings.LastIndex(join.Command, " ")+1:]
	ownCfg, err := relaynode.Join(ctx, ts.URL, token, "home", "test")
	if err != nil {
		t.Fatal(err)
	}
	if r := heartbeat(ownCfg); r.User != "alice" {
		t.Fatalf("自建节点应只接受 alice 的票据: %q", r.User)
	}

	regions := func(tok string) []string {
		var codes []string
		for _, r := range fetchNetMap(t, ts.URL, tok).Relays {
			codes = append(codes, r.Code)
		}
		return codes
	}
	if got := strings.Join(regions(tokA), ","); got != "main,"+join.Relay.Code {
		t.Fatalf("alice 应只用自建节点和主服务器: %s", got)
	}
	if got := strings.Join(regions(tokB), ","); got != "main,hk" {
		t.Fatalf("bob 应使用公共节点: %s", got)
	}

	// 别的账号看不到、改不了
	bob := newUserClient(t, ts.URL)
	bob.do("POST", "/user/api/login", map[string]string{"user": "bob", "password": "bobpass1"}, nil)
	var list struct {
		Relays []userRelay `json:"relays"`
	}
	bob.do("GET", "/user/api/relays", nil, &list)
	if len(list.Relays) != 0 {
		t.Fatalf("bob 不应看到 alice 的节点: %+v", list.Relays)
	}
	if c := bob.do("DELETE", "/user/api/relays/"+itoa(join.Relay.ID), nil, nil); c != 404 {
		t.Fatalf("bob 不能删除 alice 的节点，实际 %d", c)
	}

	// 吊销记录：bob 的设备被删除后，公共节点收到，alice 的节点收不到
	bobUser := newUserClient(t, ts.URL)
	bobUser.do("POST", "/user/api/login", map[string]string{"user": "bob", "password": "bobpass1"}, nil)
	bobUser.do("DELETE", "/user/api/devices/"+bobDev.ID, nil, nil)
	if r := heartbeat(pubCfg); len(r.Revoked) != 1 {
		t.Fatalf("公共节点应收到吊销记录: %+v", r.Revoked)
	}
	if r := heartbeat(ownCfg); len(r.Revoked) != 0 {
		t.Fatalf("alice 的节点不应收到其他账号的吊销记录: %+v", r.Revoked)
	}

	// 数量上限
	for i := 1; i < maxUserRelays; i++ {
		if c := alice.do("POST", "/user/api/relays", map[string]any{"name": "n", "url": "http://127.0.0.1:" + itoa(10+i)}, nil); c != 200 {
			t.Fatalf("第 %d 个节点添加失败: %d", i+1, c)
		}
	}
	if c := alice.do("POST", "/user/api/relays", map[string]any{"name": "n", "url": "http://127.0.0.1:99"}, nil); c != 403 {
		t.Fatalf("超过数量上限应拒绝，实际 %d", c)
	}

	// 删除自建节点后回到公共节点
	alice.do("GET", "/user/api/relays", nil, &list)
	for _, r := range list.Relays {
		alice.do("DELETE", "/user/api/relays/"+itoa(r.ID), nil, nil)
	}
	if got := strings.Join(regions(tokA), ","); got != "main,hk" {
		t.Fatalf("删除自建节点后应使用公共节点: %s", got)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	srv.CreateUser("boss", "bosspass", true)
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	machine := strings.Repeat("ab", 32)
	tok1, _ := registerMachine(t, ts.URL, "alice", "alicepass", "pc", machine)
	tok2, _ := registerMachine(t, ts.URL, "alice", "alicepass", "phone", "")

	admin := newAdminClient(t, ts.URL)
	admin.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true)
	if c, _ := admin.do("POST", "/admin/api/messages", map[string]any{"kind": "bad", "title": "x"}, true); c != 400 {
		t.Fatalf("类型错误应拒绝: %d", c)
	}
	_, popup := admin.do("POST", "/admin/api/messages", map[string]any{"kind": "popup", "title": "停机维护", "body": "今晚 23:00"}, true)
	admin.do("POST", "/admin/api/messages", map[string]any{"kind": "notice", "title": "新版本", "body": "0.7.0"}, true)

	var mr protocol.MessagesResponse
	bearer(t, "GET", ts.URL+"/api/messages", tok1, nil, &mr)
	if mr.Unread != 2 || len(mr.Messages) != 2 || mr.Messages[0].Title != "新版本" {
		t.Fatalf("应有 2 条未读，新的在前: %+v", mr)
	}
	popupID := int64(popup["id"].(float64))
	if c := bearer(t, "POST", ts.URL+"/api/messages/read", tok1, protocol.MessagesReadRequest{IDs: []int64{popupID}}, nil); c != 204 {
		t.Fatalf("标记已读失败: %d", c)
	}
	bearer(t, "GET", ts.URL+"/api/messages", tok1, nil, &mr)
	if mr.Unread != 1 {
		t.Fatalf("标记后应剩 1 条未读: %+v", mr)
	}
	// 同一台机器重新登录（新的设备密钥）：强制公告不再弹出
	tok3, _ := registerMachine(t, ts.URL, "alice", "alicepass", "pc", machine)
	bearer(t, "GET", ts.URL+"/api/messages", tok3, nil, &mr)
	for _, m := range mr.Messages {
		if m.ID == popupID && !m.Read {
			t.Fatal("同一台机器重新登录后，已读的公告不应再次未读")
		}
	}
	// 另一台机器仍是未读
	bearer(t, "GET", ts.URL+"/api/messages", tok2, nil, &mr)
	if mr.Unread != 2 {
		t.Fatalf("其他机器应仍有 2 条未读: %+v", mr)
	}
	bearer(t, "POST", ts.URL+"/api/messages/read", tok2, protocol.MessagesReadRequest{}, nil)
	bearer(t, "GET", ts.URL+"/api/messages", tok2, nil, &mr)
	if mr.Unread != 0 {
		t.Fatalf("全部标记已读后应为 0: %+v", mr)
	}

	_, list := admin.do("GET", "/admin/api/messages", nil, true)
	msgs := list["messages"].([]any)
	if r := msgs[1].(map[string]any)["reads"].(float64); r != 2 {
		t.Fatalf("强制公告应有 2 台机器已读，实际 %v", r)
	}
	ts.Close()
	srv.Close()

	// 重启后公告和已读记录都在
	srv = openTestServer(t, path)
	ts = httptest.NewServer(srv)
	defer ts.Close()
	srv.mu.Lock()
	n, reads := len(srv.messages), len(srv.messages[0].reads)
	srv.mu.Unlock()
	if n != 2 || reads != 2 {
		t.Fatalf("重启后应保留公告和已读记录: %d 条，%d 个已读", n, reads)
	}
}

func TestLinks(t *testing.T) {
	srv, _ := New(Options{Logf: t.Logf})
	srv.CreateUser("alice", "alicepass", false)
	srv.CreateUser("bob", "bobpass1", false)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	tokA, a := registerMachine(t, ts.URL, "alice", "alicepass", "a", "")
	tokB, b := registerMachine(t, ts.URL, "alice", "alicepass", "b", "")
	_, x := registerMachine(t, ts.URL, "bob", "bobpass1", "x", "")
	srv.mu.Lock()
	for _, d := range srv.devices {
		srv.online[d.NodeKey] = true
	}
	srv.mu.Unlock()
	// a 上报：到 b 直连 12ms；还混了一个其他账号的设备（不应出现）
	report(t, ts.URL, tokA, protocol.ReportRequest{Endpoints: []netip.AddrPort{}, Peers: []protocol.PeerStatus{
		{NodeKey: b.NodeKey, Direct: true, LatencyMs: 12, LAN: true},
		{NodeKey: x.NodeKey, Direct: true, LatencyMs: 1},
	}})
	var lr protocol.LinksResponse
	if c := bearer(t, "GET", ts.URL+"/api/links", tokB, nil, &lr); c != 200 {
		t.Fatalf("获取连接状态失败: %d", c)
	}
	if len(lr.Devices) != 2 || len(lr.Links) != 1 {
		t.Fatalf("应有 2 台设备、1 条连接: %+v", lr)
	}
	l := lr.Links[0]
	if l.From != a.ID || l.To != b.ID || !l.Direct || l.LatencyMs != 12 || !l.LAN {
		t.Fatalf("连接状态不对: %+v", l)
	}
}
