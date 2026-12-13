package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relaynode"
)

// adminAddRelay 用管理后台接口添加中继节点，返回加入令牌。
func adminAddRelay(t *testing.T, base, user, password, code, name, url string) string {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path string, body any) map[string]any {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MeshNet-Admin", "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %v", path, res.StatusCode, out)
		}
		return out
	}
	post("/admin/api/login", map[string]string{"user": user, "password": password})
	out := post("/admin/api/relays", map[string]string{"code": code, "name": name, "url": url})
	return out["token"].(string)
}

func peerHome(name string, region int) func(*protocol.NetMap) bool {
	return func(nm *protocol.NetMap) bool {
		for _, p := range nm.Peers {
			if p.Name == name {
				return p.Online && p.HomeRelay == region
			}
		}
		return false
	}
}

// 多中继：设备选延迟低的独立节点常驻，数据经该节点转发；节点宕机后自动退回主服务器的中继。
func TestMeshOverMultiRelay(t *testing.T) {
	var finished atomic.Bool
	logf := func(f string, a ...any) {
		if !finished.Load() {
			t.Logf(f, a...)
		}
	}
	defer finished.Store(true)

	srv := newControl(t, logf, "alice", "secret123")
	if err := srv.CreateUser("boss", "bosspass", true); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 独立中继节点（明文 HTTP，生产环境是 HTTPS）
	var node atomic.Pointer[relaynode.Node]
	rts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := node.Load(); n != nil {
			n.ServeHTTP(w, r)
			return
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	defer rts.Close()
	token := adminAddRelay(t, ts.URL, "boss", "bosspass", "hk", "香港", rts.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg, err := relaynode.Join(ctx, ts.URL, token, "hk-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	n := relaynode.New(cfg, "test", func(f string, a ...any) { logf("[hk] "+f, a...) })
	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}
	node.Store(n)
	region := n.Region().ID

	// 模拟网络位置：到香港节点 5ms，到主服务器 60ms
	probe := func(_ context.Context, url string) (time.Duration, error) {
		if strings.HasPrefix(url, rts.URL) {
			return 5 * time.Millisecond, nil
		}
		return 60 * time.Millisecond, nil
	}
	a := newNode(t, ts.URL, "alice", "secret123", "hk-laptop", logf)
	b := newNode(t, ts.URL, "alice", "secret123", "hk-desktop", logf)
	a.opts.RelayProbe, b.opts.RelayProbe = probe, probe
	a.start()
	b.start()
	nm := a.waitFor("hk-desktop 常驻香港节点", peerHome("hk-desktop", region))
	b.waitFor("hk-laptop 常驻香港节点", peerHome("hk-laptop", region))
	if len(nm.Relays) != 2 || nm.Relays[1].ID != region {
		t.Fatalf("中继列表不对: %+v", nm.Relays)
	}
	keyA := nm.Self.NodeKey

	ip := peerIP(nm, "hk-desktop")
	ln := echoServer(t, b.netstack(), ip, 7200)
	defer ln.Close()
	d := roundTrip(t, a.netstack(), netip.AddrPortFrom(ip, 7200), 1<<20)
	t.Logf("经香港节点 1MB 回显耗时 %v", d)
	if st := n.Stats()[keyA]; st.BytesSent < 1<<20 || st.BytesReceived < 1<<20 {
		t.Fatalf("数据没有经过香港节点: %+v", st)
	}

	// 节点宕机：连接断开、地址不可达，数据自动改走主服务器
	rts.Listener.Close()
	n.CloseConnections()
	before := n.Stats()[keyA]
	d = roundTrip(t, a.netstack(), netip.AddrPortFrom(ip, 7200), 256<<10)
	t.Logf("香港节点宕机后经主服务器 256KB 回显耗时 %v", d)
	if after := n.Stats()[keyA]; after.BytesSent-before.BytesSent > 64<<10 {
		t.Fatalf("节点宕机后仍有大量数据经过它: %+v → %+v", before, after)
	}

	a.stop()
	b.stop()
}
