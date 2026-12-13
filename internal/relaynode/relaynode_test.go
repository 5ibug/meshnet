package relaynode

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/stun"
)

func TestCertManager(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cm := &certManager{stateDir: dir, now: func() time.Time { return now }}
	if err := cm.ensure("hk.example.com"); err != nil {
		t.Fatal(err)
	}
	st := cm.status()
	if st.Mode != "self-signed" || st.Names[0] != "hk.example.com" || st.NotAfter.Sub(now) < 300*24*time.Hour {
		t.Fatalf("证书不对: %+v", st)
	}
	if fi, err := os.Stat(filepath.Join(dir, keyFileName)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("私钥文件: %v %v", fi, err)
	}

	// 重启（新的 certManager）后私钥沿用，指纹不变
	cm2 := &certManager{stateDir: dir, now: func() time.Time { return now }}
	cm2.ensure("hk.example.com")
	if cm2.status().Pin != st.Pin {
		t.Fatal("重启后指纹变了")
	}

	// 快到期时自动续签：证书换新，指纹不变
	now = now.Add(340 * 24 * time.Hour)
	cm2.ensure("hk.example.com")
	st2 := cm2.status()
	if !st2.NotAfter.After(st.NotAfter) || st2.Pin != st.Pin {
		t.Fatalf("续签不对: %+v → %+v", st, st2)
	}

	// 地址改成 IP：重新签发，证书里是 IP
	cm2.ensure("203.0.113.7")
	if st3 := cm2.status(); st3.Names[0] != "203.0.113.7" || st3.Pin != st.Pin {
		t.Fatalf("改地址后证书不对: %+v", st3)
	}
	c, _ := cm2.getCertificate(nil)
	if c == nil || c.Leaf == nil {
		t.Fatal("没有证书")
	}
}

func TestSTUN(t *testing.T) {
	n := New(Config{}, Options{})
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go n.ServeSTUN(pc)

	c, err := net.Dial("udp", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tx, req := stun.Request()
	c.Write(req)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1500)
	nr, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	gotTx, addr, err := stun.ParseResponse(buf[:nr])
	if err != nil || gotTx != tx || addr.String() != c.LocalAddr().String() {
		t.Fatalf("STUN 响应不对: %v %v %v（本机 %v）", err, gotTx == tx, addr, c.LocalAddr())
	}
	// 非 STUN 数据不回应
	c.Write([]byte("hello"))
	c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := c.Read(buf); err == nil {
		t.Fatal("不应回应非 STUN 数据")
	}
}

// 自动升级：心跳返回新版本 → 下载、校验、替换自身 → 请求重启。
func TestAutoUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("用 shell 脚本模拟新版本程序")
	}
	newBin := []byte("#!/bin/sh\necho 0.6.1\n")
	sum := sha256.Sum256(newBin)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/relay-node/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RelayHeartbeatRequest
		json.NewDecoder(r.Body).Decode(&req)
		resp := protocol.RelayHeartbeatResponse{
			Region:    protocol.RelayRegion{ID: 2, Code: "hk", Name: "香港", URL: "https://hk.example.com:8443"},
			Enabled:   true,
			TicketKey: base64.StdEncoding.EncodeToString(pub),
		}
		if req.Version == "0.6.0" {
			resp.Update = &protocol.RelayUpdate{Version: "0.6.1", URL: srvURL + "/relay/download/meshrelay-linux-amd64",
				Size: int64(len(newBin)), SHA256: hex.EncodeToString(sum[:])}
		}
		json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /relay/download/meshrelay-linux-amd64", func(w http.ResponseWriter, r *http.Request) { w.Write(newBin) })
	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	exe := filepath.Join(t.TempDir(), "meshrelay")
	os.WriteFile(exe, []byte("old"), 0o755)
	restarted := make(chan string, 1)
	n := New(Config{Server: ts.URL, ID: 2, Secret: "s"}, Options{Version: "0.6.0", Exe: exe, Logf: t.Logf,
		Restart: func(reason string) { restarted <- reason }})
	if err := n.Heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-restarted:
		t.Logf("重启原因: %s", reason)
	case <-time.After(10 * time.Second):
		t.Fatal("没有完成升级")
	}
	if b, _ := os.ReadFile(exe); string(b) != string(newBin) {
		t.Fatalf("程序没有被替换: %q", b)
	}
	// 临时目录已清理
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".meshrelay-update-*")); len(m) != 0 {
		t.Fatalf("临时目录没有清理: %v", m)
	}

	// 校验失败：不替换，记录错误，一小时内不重试
	newBin = []byte("#!/bin/sh\necho tampered\n")
	os.WriteFile(exe, []byte("old"), 0o755)
	n2 := New(Config{Server: ts.URL, ID: 2, Secret: "s"}, Options{Version: "0.6.0", Exe: exe, Logf: t.Logf,
		Restart: func(reason string) { restarted <- reason }})
	n2.Heartbeat(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for {
		n2.mu.Lock()
		e := n2.updateErr
		n2.mu.Unlock()
		if e != "" {
			t.Logf("升级失败: %s", e)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("没有记录升级失败")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("校验失败时不应替换程序")
	}
	select {
	case <-restarted:
		t.Fatal("升级失败不应重启")
	default:
	}
}

// 管理后台改了端口：节点请求重启，按新端口监听。
func TestPortChangeRestart(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	port := "8443"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(protocol.RelayHeartbeatResponse{
			Region:    protocol.RelayRegion{ID: 2, Code: "hk", URL: "https://hk.example.com:" + port, STUNPort: 3478},
			Enabled:   true,
			TicketKey: base64.StdEncoding.EncodeToString(pub),
		})
	}))
	defer ts.Close()
	restarted := make(chan string, 1)
	var saved protocol.RelayRegion
	n := New(Config{Server: ts.URL, ID: 2, Secret: "s"}, Options{Logf: t.Logf,
		Restart:  func(reason string) { restarted <- reason },
		OnRegion: func(r protocol.RelayRegion) { saved = r }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if saved.URL != "https://hk.example.com:8443" {
		t.Fatalf("节点配置没有保存: %+v", saved)
	}
	n.Heartbeat(ctx)
	select {
	case r := <-restarted:
		t.Fatalf("端口没变不应重启: %s", r)
	default:
	}
	port = "9443"
	n.Heartbeat(ctx)
	select {
	case r := <-restarted:
		t.Logf("重启原因: %s", r)
	default:
		t.Fatal("端口变了应该重启")
	}
}
