package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/update"
)

func TestBackendUpdateCheck(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/release/latest" || r.URL.Query().Get("current") != "0.1.0" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(update.Info{Version: "0.2.0", Notes: "新功能", PageURL: "http://x/#download"})
	}))
	defer ts.Close()

	old := updateFirstDelay
	updateFirstDelay = 10 * time.Millisecond
	defer func() { updateFirstDelay = old }()

	path := filepath.Join(t.TempDir(), "state.json")
	if err := (&State{Server: ts.URL}).Save(path); err != nil {
		t.Fatal(err)
	}
	b := NewBackend(Options{StatePath: path, Version: "0.1.0", Logf: t.Logf})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.updateLoop(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if u := b.Status().Update; u != nil {
			if u.Version != "0.2.0" || u.Notes != "新功能" {
				t.Fatalf("更新信息不对: %+v", u)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("没有检查到新版本")
}

func TestBackendInstallUpdate(t *testing.T) {
	info := update.Info{Version: "0.2.0", URL: "https://x/meshnet.tar.gz", SHA256: strings.Repeat("a", 64), PageURL: "http://x/#download"}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(info)
	}))
	defer ts.Close()
	old := updateFirstDelay
	updateFirstDelay = 10 * time.Millisecond
	defer func() { updateFirstDelay = old }()

	path := filepath.Join(t.TempDir(), "state.json")
	if err := (&State{Server: ts.URL}).Save(path); err != nil {
		t.Fatal(err)
	}

	// 前台运行：不能安装，也不能开启自动更新
	fg := NewBackend(Options{StatePath: path, Version: "0.1.0", Logf: t.Logf})
	if _, err := fg.InstallUpdate(context.Background()); err == nil {
		t.Error("前台运行时不应能安装更新")
	}
	on := true
	if err := fg.SetPrefs(Prefs{AutoUpdate: &on}); err == nil {
		t.Error("前台运行时不应能开启自动更新")
	}

	// 系统服务：开启自动更新后，发现新版本自动安装，然后 Run 返回 ErrRestart
	b := NewBackend(Options{StatePath: path, Version: "0.1.0", Service: true, Logf: t.Logf})
	installed := make(chan string, 1)
	b.installFn = func(ctx context.Context, server string, i *update.Info) error {
		installed <- i.Version
		return nil
	}
	if err := b.SetPrefs(Prefs{AutoUpdate: &on}); err != nil {
		t.Fatal(err)
	}
	if st := b.Status(); !st.AutoUpdate || !st.CanInstall {
		t.Fatalf("状态不对：auto=%v can=%v", st.AutoUpdate, st.CanInstall)
	}
	done := make(chan error, 1)
	go func() { done <- b.Run(context.Background()) }()
	select {
	case v := <-installed:
		if v != "0.2.0" {
			t.Fatalf("安装的版本不对：%s", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有自动安装")
	}
	select {
	case err := <-done:
		if err != ErrRestart {
			t.Fatalf("Run 应返回 ErrRestart：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("安装后没有退出")
	}
}

func TestBackendInstallFailure(t *testing.T) {
	info := update.Info{Version: "0.2.0", URL: "https://x/meshnet.tar.gz", SHA256: strings.Repeat("a", 64)}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(info)
	}))
	defer ts.Close()
	path := filepath.Join(t.TempDir(), "state.json")
	(&State{Server: ts.URL}).Save(path)
	b := NewBackend(Options{StatePath: path, Version: "0.1.0", Service: true, Logf: t.Logf})
	b.installFn = func(context.Context, string, *update.Info) error { return errors.New("磁盘已满") }
	v, err := b.InstallUpdate(context.Background())
	if err != nil || v != "0.2.0" {
		t.Fatalf("InstallUpdate = %q, %v", v, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := b.Status(); st.Installing == "" && st.InstallError != "" {
			if st.InstallError != "磁盘已满" {
				t.Fatalf("错误不对：%q", st.InstallError)
			}
			if b.restarting {
				t.Fatal("失败时不应重启")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("没有报告安装失败")
}
