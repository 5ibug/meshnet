package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/client"
)

func TestSyncService(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // 设置文件写到临时目录
	oldVer, oldInstall := version, svcInstall
	defer func() { version, svcInstall = oldVer, oldInstall }()
	version = "0.7.0"
	calls := make(chan string, 4)
	svcInstall = func(prompt string) error { calls <- prompt; return errors.New("已取消") }

	g := &gui{}
	g.upd = newUpdater(g)
	old := &client.Status{Version: "0.6.0"}
	wait := func() (string, bool) {
		select {
		case p := <-calls:
			return p, true
		case <-time.After(300 * time.Millisecond):
			return "", false
		}
	}

	g.syncService(old) // 刚发现：先等一会儿
	if _, ok := wait(); ok {
		t.Fatal("刚发现版本不一致就安装了")
	}
	g.syncService(&client.Status{Version: "0.7.0"}) // 版本一致：重新计时
	if !svcSync.since.IsZero() {
		t.Fatal("版本一致时应清除计时")
	}
	g.syncService(old)
	svcSync.since = time.Now().Add(-svcSyncDelay - time.Second)
	g.syncService(old)
	p, ok := wait()
	if !ok || !strings.Contains(p, "0.7.0") || !strings.Contains(p, "0.6.0") {
		t.Fatalf("应自动更新后台服务，提示 %q", p)
	}
	for !func() bool { svcSync.Lock(); defer svcSync.Unlock(); return !svcSync.busy }() {
		time.Sleep(10 * time.Millisecond)
	}
	// 同一版本只自动提示一次（用户取消后不再反复弹授权）
	svcSync.since = time.Now().Add(-time.Hour)
	g.syncService(old)
	if _, ok := wait(); ok {
		t.Fatal("同一版本提示了两次")
	}
	b, _ := os.ReadFile(configPath())
	if !strings.Contains(string(b), `"svc_prompted": "0.7.0"`) {
		t.Fatalf("没有记住已提示的版本：%s", b)
	}
	// 开发版本不比较
	version = "dev"
	svcSync.since = time.Time{}
	g.upd.svcPrompted = ""
	g.syncService(old)
	svcSync.since = time.Now().Add(-time.Hour)
	g.syncService(old)
	if _, ok := wait(); ok {
		t.Fatal("开发版本不应自动更新后台服务")
	}
}
