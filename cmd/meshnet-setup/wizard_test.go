package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBackend 模拟安装：每一步之间等 delay，service 那步可以设成失败。
type fakeBackend struct {
	inf     setupInfo
	delay   time.Duration
	fail    error
	res     result
	mu      sync.Mutex
	steps   []string
	opts    installOptions
	opened  int
	release chan struct{} // 不为 nil 时在 service 步骤等待
}

func (f *fakeBackend) info() setupInfo { return f.inf }
func (f *fakeBackend) launch() {
	f.mu.Lock()
	f.opened++
	f.mu.Unlock()
}
func (f *fakeBackend) run(ids []string, step func(string)) (result, error) {
	for _, id := range ids {
		step(id)
		f.mu.Lock()
		f.steps = append(f.steps, id)
		f.mu.Unlock()
		if id == stepService && f.release != nil {
			<-f.release
		}
		time.Sleep(f.delay)
	}
	return f.res, f.fail
}
func (f *fakeBackend) install(o installOptions, step func(string)) (result, error) {
	f.mu.Lock()
	f.opts = o
	f.mu.Unlock()
	return f.run([]string{stepClose, stepFiles, stepShortcut, stepService}, step)
}
func (f *fakeBackend) uninstall(step func(string)) (result, error) {
	return f.run([]string{stepClose, stepService, stepFiles}, step)
}

func call(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, &b))
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func waitDone(t *testing.T, h http.Handler) map[string]any {
	t.Helper()
	for i := 0; i < 200; i++ {
		_, st := call(t, h, "GET", "/api/state", nil)
		if st["done"] == true {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("没有完成")
	return nil
}

func TestWizardInstall(t *testing.T) {
	quit := make(chan struct{}, 1)
	fb := &fakeBackend{
		inf:     setupInfo{Mode: "install", Version: "0.6.2", Installed: "0.6.1", Dir: `C:\Users\a\AppData\Local\Programs\MeshNet`},
		res:     result{OldDirs: []string{`C:\Users\a\Desktop\meshnet-windows-amd64`}},
		release: make(chan struct{}),
	}
	z := newWizard(fb, func() { quit <- struct{}{} })
	h := z.handler()

	if code, inf := call(t, h, "GET", "/api/info", nil); code != 200 || inf["installed"] != "0.6.1" || inf["mode"] != "install" {
		t.Fatalf("info: %d %v", code, inf)
	}
	// 页面和样式能取到
	for _, p := range []string{"/", "/setup.js", "/setup.css"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	if code, _ := call(t, h, "POST", "/api/run", map[string]any{"desktop": false}); code != 204 {
		t.Fatalf("run: %d", code)
	}
	// 进行中：不能再次开始、不能取消或关闭
	if code, _ := call(t, h, "POST", "/api/run", nil); code != 409 {
		t.Fatalf("重复开始应拒绝: %d", code)
	}
	for i := 0; i < 100 && !strings.Contains(stepsOf(fb), stepService); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if _, st := call(t, h, "GET", "/api/state", nil); st["running"] != true || st["step"] != stepService {
		t.Fatalf("应停在后台服务步骤: %v", st)
	}
	if code, _ := call(t, h, "POST", "/api/cancel", nil); code != 409 || !z.busy() {
		t.Fatalf("进行中不能取消: %d", code)
	}
	close(fb.release)
	st := waitDone(t, h)
	if st["error"] != nil || len(st["old_dirs"].([]any)) != 1 {
		t.Fatalf("完成状态不对: %v", st)
	}
	if fb.opts.Desktop {
		t.Fatal("没选桌面快捷方式")
	}
	if code, _ := call(t, h, "POST", "/api/finish", map[string]any{"launch": true}); code != 204 {
		t.Fatalf("finish: %d", code)
	}
	select {
	case <-quit:
	case <-time.After(time.Second):
		t.Fatal("完成后应退出")
	}
	if fb.opened != 1 {
		t.Fatal("勾选了打开 MeshNet")
	}
}

func TestWizardFailAndUninstall(t *testing.T) {
	fb := &fakeBackend{inf: setupInfo{Mode: "install", Version: "0.6.2"}, fail: errors.New("磁盘满了")}
	z := newWizard(fb, func() {})
	h := z.handler()
	call(t, h, "POST", "/api/run", map[string]any{"desktop": true})
	st := waitDone(t, h)
	if st["error"] != "磁盘满了" {
		t.Fatalf("应报告错误: %v", st)
	}
	call(t, h, "POST", "/api/finish", map[string]any{"launch": true})
	if fb.opened != 0 {
		t.Fatal("失败时不应打开 MeshNet")
	}

	un := &fakeBackend{inf: setupInfo{Mode: "uninstall", Installed: "0.6.2"}}
	z = newWizard(un, func() {})
	h = z.handler()
	call(t, h, "POST", "/api/run", nil)
	waitDone(t, h)
	if got := stepsOf(un); got != "close,service,files" {
		t.Fatalf("卸载步骤: %s", got)
	}
	call(t, h, "POST", "/api/finish", map[string]any{"launch": true})
	if un.opened != 0 {
		t.Fatal("卸载后不应打开 MeshNet")
	}
}

func stepsOf(f *fakeBackend) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.steps, ",")
}

// TestPreview 在浏览器里预览安装向导（开发用）：
//
//	MESHNET_SETUP_PREVIEW=127.0.0.1:18097 go test -run TestPreview ./cmd/meshnet-setup
//
// MESHNET_SETUP_MODE=uninstall 预览卸载；MESHNET_SETUP_INSTALLED 设置已安装的版本。
func TestPreview(t *testing.T) {
	addr := os.Getenv("MESHNET_SETUP_PREVIEW")
	if addr == "" {
		t.Skip("设置 MESHNET_SETUP_PREVIEW 后预览")
	}
	mode := os.Getenv("MESHNET_SETUP_MODE")
	if mode == "" {
		mode = "install"
	}
	var z *wizard
	mk := func() {
		fb := &fakeBackend{
			inf:   setupInfo{Mode: mode, Version: "0.6.2", Installed: os.Getenv("MESHNET_SETUP_INSTALLED"), Dir: `C:\Users\wang\AppData\Local\Programs\MeshNet`},
			delay: 900 * time.Millisecond,
			res: result{
				OldDirs:  []string{`C:\Users\wang\Desktop\meshnet-windows-amd64`},
				Warnings: nil,
			},
		}
		z = newWizard(fb, func() {})
	}
	mk()
	mux := http.NewServeMux()
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		if m := r.URL.Query().Get("mode"); m != "" {
			mode = m
		}
		os.Setenv("MESHNET_SETUP_INSTALLED", r.URL.Query().Get("installed"))
		mk()
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { z.handler().ServeHTTP(w, r) }))
	t.Log(http.ListenAndServe(addr, mux))
}
