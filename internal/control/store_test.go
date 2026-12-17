package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

func newKey(t *testing.T) key.Public {
	t.Helper()
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	return k.Public()
}

func openTestServer(t *testing.T, path string) *Server {
	t.Helper()
	srv, err := New(Options{DataPath: path, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func TestStorePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	if err := srv.CreateUser("alice", "secret1", true); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateUser("bob", "secret2", false); err != nil {
		t.Fatal(err)
	}
	k1, k2 := newKey(t), newKey(t)
	srv.mu.Lock()
	if _, _, msg := srv.loginDeviceLocked("alice", k1, "laptop", "darwin", "测试", ""); msg != "" {
		t.Fatal(msg)
	}
	if _, _, msg := srv.loginDeviceLocked("alice", k2, "nas", "linux", "测试", ""); msg != "" {
		t.Fatal(msg)
	}
	srv.devices[k2].Routes = []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	srv.devices[k2].ApprovedRoutes = []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	srv.allowSignup = false
	srv.releases["1.0.0"] = &releaseRec{Version: "1.0.0", Notes: "第一版", Created: time.Now(), Files: []*releaseFile{
		{Platform: "darwin", Name: "a.zip", Size: 3, SHA256: "abc", Uploaded: time.Now()},
		{Platform: "linux-amd64", Name: "b.tar.gz", External: "https://example.com/b.tar.gz"},
	}}
	srv.saveLocked()
	ip1 := srv.devices[k1].IP
	srv.mu.Unlock()
	srv.Close()

	// 重启后数据完整
	srv = openTestServer(t, path)
	srv.mu.Lock()
	if len(srv.users) != 2 || !srv.users["alice"].Admin || srv.users["bob"].Admin {
		t.Fatalf("账号不对: %+v", srv.users)
	}
	if len(srv.devices) != 2 || srv.devices[k1].IP != ip1 || srv.devices[k1].Name != "laptop" {
		t.Fatalf("设备不对: %+v", srv.devices[k1])
	}
	if got := srv.devices[k2].ApprovedRoutes; len(got) != 1 || got[0].String() != "192.168.1.0/24" {
		t.Fatalf("子网路由没保存: %v", got)
	}
	if srv.byToken[srv.devices[k1].TokenHash] == nil {
		t.Fatal("令牌索引没恢复")
	}
	if srv.allowSignup {
		t.Fatal("开放注册设置没保存")
	}
	r := srv.releases["1.0.0"]
	if r == nil || len(r.Files) != 2 || r.Files[0].SHA256 != "abc" || r.Files[1].External == "" {
		t.Fatalf("版本不对: %+v", r)
	}

	// 删除设备后用同一公钥重新登录（新 ID，同一公钥，UNIQUE 约束不能冲突）
	srv.removeDeviceLocked(srv.devices[k1])
	if _, _, msg := srv.loginDeviceLocked("alice", k1, "laptop2", "darwin", "测试", ""); msg != "" {
		t.Fatal(msg)
	}
	newID := srv.devices[k1].ID
	// 删除账号、版本
	delete(srv.users, "bob")
	delete(srv.releases, "1.0.0")
	srv.saveLocked()
	srv.mu.Unlock()
	srv.Close()

	srv = openTestServer(t, path)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.users["bob"] != nil || len(srv.users) != 1 {
		t.Fatal("删除的账号又出现了")
	}
	if d := srv.devices[k1]; d == nil || d.ID != newID || d.Name != "laptop2" {
		t.Fatalf("重新登录的设备不对: %+v", d)
	}
	if len(srv.releases) != 0 {
		t.Fatal("删除的版本又出现了")
	}
	var n int
	srv.db.db.QueryRow(`SELECT count(*) FROM release_files`).Scan(&n)
	if n != 0 {
		t.Fatalf("版本文件没有随版本删除: %d", n)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("数据库文件权限应为 0600: %v %v", fi.Mode(), err)
	}
}

func TestStoreOnlyWritesChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	for _, n := range []string{"u1", "u2", "u3"} {
		if err := srv.CreateUser(n, "secret1", false); err != nil {
			t.Fatal(err)
		}
	}
	// 直接改数据库里的一行；之后的保存如果没碰这一行，它应保持被改后的样子
	if _, err := srv.db.db.Exec(`UPDATE users SET created = 'marker' WHERE name = 'u1'`); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.users["u2"].Disabled = true
	srv.saveLocked()
	srv.mu.Unlock()
	var c string
	var dis bool
	srv.db.db.QueryRow(`SELECT created FROM users WHERE name = 'u1'`).Scan(&c)
	srv.db.db.QueryRow(`SELECT disabled FROM users WHERE name = 'u2'`).Scan(&dis)
	if c != "marker" {
		t.Fatalf("没变化的行被重写了: %q", c)
	}
	if !dis {
		t.Fatal("变化的行没写入")
	}
}

func TestStoreImportsLegacyJSON(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "data.json")
	k := newKey(t)
	now := time.Now().Truncate(time.Second)
	allow := false
	legacy := persisted{
		Users:    []*userRec{{Name: "alice", PasswordHash: []byte("$2a$10$hash"), Admin: true, Created: now}},
		Devices:  []*deviceRec{{ID: "d1", User: "alice", Name: "pc", OS: "windows", NodeKey: k, IP: netip.MustParseAddr("10.88.0.1"), TokenHash: "th", Created: now, LastSeen: now}},
		Settings: &settings{AllowSignup: &allow},
		Releases: []*releaseRec{{Version: "0.4.0", Notes: "n", Published: true, Created: now, PublishedAt: now, Files: []*releaseFile{{Platform: "darwin", Name: "MeshNet-macos.zip", Size: 10, SHA256: "s"}}}},
	}
	b, _ := json.Marshal(legacy)
	if err := os.WriteFile(jsonPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	// 旧参数 -data data.json：自动改用 data.db 并导入
	srv := openTestServer(t, jsonPath)
	if _, err := os.Stat(filepath.Join(dir, "data.db")); err != nil {
		t.Fatalf("没有创建 data.db: %v", err)
	}
	check := func(srv *Server) {
		t.Helper()
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if u := srv.users["alice"]; u == nil || !u.Admin || string(u.PasswordHash) != "$2a$10$hash" || !u.Created.Equal(now) {
			t.Fatalf("账号导入不对: %+v", u)
		}
		if d := srv.devices[k]; d == nil || d.IP.String() != "10.88.0.1" || srv.byToken["th"] != d || !d.LastSeen.Equal(now) {
			t.Fatalf("设备导入不对: %+v", d)
		}
		if srv.allowSignup {
			t.Fatal("设置导入不对")
		}
		if r := srv.releases["0.4.0"]; r == nil || !r.Published || len(r.Files) != 1 || r.Files[0].Name != "MeshNet-macos.zip" {
			t.Fatalf("版本导入不对: %+v", r)
		}
	}
	check(srv)
	srv.Close()
	if _, err := os.Stat(jsonPath); err != nil {
		t.Fatal("旧 JSON 文件应保留，方便回退")
	}

	// 新参数 -data data.db：直接读数据库，不会重复导入（改掉 JSON 也不影响）
	os.WriteFile(jsonPath, []byte(`{"users":[]}`), 0o600)
	srv = openTestServer(t, filepath.Join(dir, "data.db"))
	check(srv)
}

func TestStoreRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	srv.db.db.Exec(`PRAGMA user_version = 99`)
	srv.Close()
	if _, err := New(Options{DataPath: path, Logf: t.Logf}); err == nil {
		t.Fatal("数据库版本比程序新时应拒绝启动")
	}
}

// 设备上报的客户端版本会保存下来，重启后、设备离线时后台仍能看到。
func TestDeviceVersionPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	srv := openTestServer(t, path)
	srv.CreateUser("alice", "alicepass", false)
	ts := httptest.NewServer(srv)
	tok, self, _ := registerDevice(t, ts.URL, "alice", "alicepass", "laptop")
	if c := report(t, ts.URL, tok, protocol.ReportRequest{Version: "0.5.0"}); c != http.StatusNoContent {
		t.Fatalf("上报失败: %d", c)
	}
	report(t, ts.URL, tok, protocol.ReportRequest{Version: "0.6.0"})
	report(t, ts.URL, tok, protocol.ReportRequest{})                                  // 旧客户端不带版本：保留上次的
	report(t, ts.URL, tok, protocol.ReportRequest{Version: strings.Repeat("9", 100)}) // 过长的忽略
	ts.Close()
	srv.Close()

	srv = openTestServer(t, path)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	devs := srv.adminDevicesLocked()
	if len(devs) != 1 || devs[0].Name != "laptop" || devs[0].Online {
		t.Fatalf("设备不对: %+v", devs)
	}
	if devs[0].Version != "0.6.0" || srv.devices[self.NodeKey].Version != "0.6.0" {
		t.Fatalf("版本没保存: %q", devs[0].Version)
	}
}
