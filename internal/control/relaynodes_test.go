package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
	"github.com/5ibug/meshnet/internal/relaynode"
)

func rawHeartbeat(t *testing.T, base string, cfg relaynode.Config) (int, *protocol.RelayHeartbeatResponse) {
	t.Helper()
	b, _ := json.Marshal(protocol.RelayHeartbeatRequest{Version: "test"})
	r, _ := http.NewRequest("POST", base+"/api/relay-node/heartbeat", bytes.NewReader(b))
	r.Header.Set("Authorization", fmt.Sprintf("Relay %d:%s", cfg.ID, cfg.Secret))
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out protocol.RelayHeartbeatResponse
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, &out
}

func relayTicket(t *testing.T, base, token string) (int, string) {
	t.Helper()
	r, _ := http.NewRequest("POST", base+"/api/relay-ticket", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out protocol.RelayTicketResponse
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out.Ticket
}

func TestRelayNodes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.db")
	binDir := filepath.Join(dir, "bin")
	os.MkdirAll(binDir, 0o755)
	srv, err := New(Options{DataPath: path, RelayBinDir: binDir, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.CreateUser("boss", "bosspass", true)
	srv.CreateUser("alice", "alicepass", false)
	tokA, selfA, _ := registerDevice(t, ts.URL, "alice", "alicepass", "a")
	tokB, _, _ := registerDevice(t, ts.URL, "alice", "alicepass", "b")

	admin := newAdminClient(t, ts.URL)
	if code, _ := admin.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true); code != 200 {
		t.Fatalf("登录失败: %d", code)
	}

	// 添加节点：校验输入
	for _, bad := range []map[string]string{
		{"code": "HK!", "name": "香港", "url": "https://hk.example.com"},
		{"code": "main", "name": "主", "url": "https://hk.example.com"},
		{"code": "hk", "name": "", "url": "https://hk.example.com"},
		{"code": "hk", "name": "香港", "url": "ftp://hk.example.com"},
		{"code": "hk", "name": "香港", "url": "https://hk.example.com/path"},
	} {
		if code, out := admin.do("POST", "/admin/api/relays", bad, true); code != 400 {
			t.Fatalf("应拒绝 %v，实际 %d %v", bad, code, out)
		}
	}
	code, out := admin.do("POST", "/admin/api/relays", map[string]string{"code": "HK", "name": "香港", "url": "https://hk.example.com/"}, true)
	if code != 200 {
		t.Fatalf("添加节点失败: %d %v", code, out)
	}
	cmd, _ := out["command"].(string)
	token, _ := out["token"].(string)
	if !strings.Contains(cmd, ts.URL+"/relay/install.sh") || !strings.HasSuffix(cmd, "--join "+token) {
		t.Fatalf("加入命令不对: %q", cmd)
	}
	rel := out["relay"].(map[string]any)
	if rel["code"] != "hk" || rel["url"] != "https://hk.example.com" || rel["joined"] != false {
		t.Fatalf("节点信息不对: %v", rel)
	}
	id := int(rel["id"].(float64))
	if id != 2 {
		t.Fatalf("第一个节点的区域 ID 应为 2，实际 %d", id)
	}
	if code, _ := admin.do("POST", "/admin/api/relays", map[string]string{"code": "hk", "name": "香港2", "url": "https://hk2.example.com"}, true); code != 409 {
		t.Fatalf("重复代号应被拒绝: %d", code)
	}

	// 未加入的节点不下发
	if nm := fetchNetMap(t, ts.URL, tokA); len(nm.Relays) != 0 {
		t.Fatalf("未加入的节点不应下发: %+v", nm.Relays)
	}

	// 加入：错误令牌被拒绝；令牌只能用一次
	ctx := context.Background()
	if _, err := relaynode.Join(ctx, ts.URL, "wrong", "hk-1", "test"); err == nil {
		t.Fatal("错误令牌竟然加入成功")
	}
	cfg, err := relaynode.Join(ctx, ts.URL, token, "hk-1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relaynode.Join(ctx, ts.URL, token, "hk-1", "test"); err == nil {
		t.Fatal("加入令牌被重复使用")
	}

	// 心跳后节点上线，下发给客户端
	node := relaynode.New(cfg, "test", t.Logf)
	if err := node.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if r := node.Region(); r.ID != id || r.Code != "hk" || r.URL != "https://hk.example.com" {
		t.Fatalf("节点配置不对: %+v", r)
	}
	nm := fetchNetMap(t, ts.URL, tokA)
	if len(nm.Relays) != 2 || nm.Relays[0].ID != protocol.RelayRegionControl || nm.Relays[1].ID != id || nm.Relays[1].URL != "https://hk.example.com" {
		t.Fatalf("中继列表不对: %+v", nm.Relays)
	}

	// 票据：用控制服务器的公钥能验证，身份正确
	code, tk := relayTicket(t, ts.URL, tokA)
	if code != 200 {
		t.Fatalf("申请票据失败: %d", code)
	}
	pub, _ := relay.ParseTicketKey(srv.ticketPublicKey())
	ticket, err := relay.VerifyTicket(pub, tk, time.Now())
	if err != nil || ticket.NodeKey != selfA.NodeKey || ticket.User != "alice" {
		t.Fatalf("票据不对: %v %+v", err, ticket)
	}
	if code, _ := relayTicket(t, ts.URL, "bad-token"); code != 401 {
		t.Fatalf("无效令牌申请票据应返回 401: %d", code)
	}

	// 设备上报常驻中继后，其他设备看到（只有在线设备的上报才会下发）
	srv.setOnline(selfA.NodeKey, true, "session-a")
	report(t, ts.URL, tokA, protocol.ReportRequest{HomeRelay: id, RelayLatency: map[int]float64{1: 80, id: 20}})
	nm = fetchNetMap(t, ts.URL, tokB)
	if len(nm.Peers) != 1 || nm.Peers[0].HomeRelay != id {
		t.Fatalf("对端常驻中继不对: %+v", nm.Peers)
	}
	code, out = admin.do("GET", "/admin/api/relays", nil, true)
	list := out["relays"].([]any)
	if code != 200 || len(list) != 2 || out["bin_ok"] != false {
		t.Fatalf("节点列表不对: %d %v", code, out)
	}
	hk := list[1].(map[string]any)
	if hk["online"] != true || hk["joined"] != true || hk["hostname"] != "hk-1" {
		t.Fatalf("节点状态不对: %v", hk)
	}

	// 停用：不再下发，对端常驻中继也不再生效
	if code, _ := admin.do("PATCH", fmt.Sprintf("/admin/api/relays/%d", id), map[string]any{"enabled": false}, true); code != 200 {
		t.Fatalf("停用失败: %d", code)
	}
	nm = fetchNetMap(t, ts.URL, tokB)
	if len(nm.Relays) != 0 || nm.Peers[0].HomeRelay != 0 {
		t.Fatalf("停用后仍下发: %+v %+v", nm.Relays, nm.Peers)
	}
	admin.do("PATCH", fmt.Sprintf("/admin/api/relays/%d", id), map[string]any{"enabled": true}, true)

	// 移除设备 A：心跳返回吊销记录
	srv.mu.Lock()
	devA := srv.devices[selfA.NodeKey]
	srv.mu.Unlock()
	if code, _ := admin.do("DELETE", "/admin/api/devices/"+devA.ID, nil, true); code != 204 {
		t.Fatalf("移除设备失败: %d", code)
	}
	code, hb := rawHeartbeat(t, ts.URL, cfg)
	if code != 200 || len(hb.Revoked) != 1 || hb.Revoked[0].NodeKey != selfA.NodeKey {
		t.Fatalf("吊销列表不对: %d %+v", code, hb.Revoked)
	}

	// 安装脚本与程序下载
	res, err := http.Get(ts.URL + "/relay/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(script), `SERVER="`+ts.URL+`"`) || strings.Contains(string(script), "__MESHNET_SERVER__") {
		t.Fatal("安装脚本中的服务器地址没有替换")
	}
	if res, _ := http.Get(ts.URL + "/relay/download/meshrelay-linux-amd64"); res.StatusCode != 404 {
		t.Fatalf("没有程序时应返回 404: %d", res.StatusCode)
	}
	bin := []byte("fake meshrelay")
	os.WriteFile(filepath.Join(binDir, "meshrelay-linux-amd64"), bin, 0o644)
	sum := sha256.Sum256(bin)
	res, _ = http.Get(ts.URL + "/relay/download/meshrelay-linux-amd64.sha256")
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.HasPrefix(string(b), hex.EncodeToString(sum[:])+"  ") {
		t.Fatalf("校验和不对: %q", b)
	}
	res, _ = http.Get(ts.URL + "/relay/download/meshrelay-linux-amd64")
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(b, bin) {
		t.Fatal("下载内容不对")
	}
	for _, bad := range []string{"meshrelay-linux-386", "..%2Fdata.db", "meshcontrol"} {
		if res, _ := http.Get(ts.URL + "/relay/download/" + bad); res.StatusCode != 404 {
			t.Fatalf("%s 应返回 404: %d", bad, res.StatusCode)
		}
	}

	// 重启后节点与票据密钥保留：之前的票据仍能验证
	ts.Close()
	srv.Close()
	srv2 := openTestServer(t, path)
	ts2 := httptest.NewServer(srv2)
	defer ts2.Close()
	pub2, _ := relay.ParseTicketKey(srv2.ticketPublicKey())
	if _, err := relay.VerifyTicket(pub2, tk, time.Now()); err != nil {
		t.Fatalf("重启后票据密钥变了: %v", err)
	}
	cfg.Server = ts2.URL
	if code, hb := rawHeartbeat(t, ts2.URL, cfg); code != 200 || hb.Region.Code != "hk" || !hb.Enabled {
		t.Fatalf("重启后节点丢失: %d %+v", code, hb)
	}

	// 删除节点：凭据作废
	admin2 := newAdminClient(t, ts2.URL)
	admin2.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true)
	if code, _ := admin2.do("DELETE", fmt.Sprintf("/admin/api/relays/%d", id), nil, true); code != 204 {
		t.Fatalf("删除节点失败: %d", code)
	}
	if code, _ := rawHeartbeat(t, ts2.URL, cfg); code != 401 {
		t.Fatalf("删除后心跳应返回 401: %d", code)
	}
	nm = fetchNetMap(t, ts2.URL, tokB)
	if len(nm.Relays) != 0 {
		t.Fatalf("删除后仍下发: %+v", nm.Relays)
	}
}
