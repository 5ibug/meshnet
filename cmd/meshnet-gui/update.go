package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/update"
)

// 更新检查：启动后不久检查一次，之后每 6 小时一次；发现新版本时打开窗口显示更新提示。
// “跳过此版本”记在用户配置目录的 gui.json 里（重要更新不能跳过）。

const (
	updateFirstDelay = 8 * time.Second
	updateInterval   = 6 * time.Hour
)

type updater struct {
	g *gui

	mu        sync.Mutex
	info      *update.Info
	checked   time.Time
	err       string
	skip      string          // 用户选择跳过的版本
	dismissed map[string]bool // 本次运行中点过“稍后”的版本
	shown     map[string]bool // 本次运行中已经弹出过窗口的版本
	wake      chan struct{}

	installing  bool   // 正在下载安装
	autoFailed  string // 自动安装失败过的版本（不再自动重试）
	svcPrompted string // 见 guiConfig.SvcPrompted
}

// manualError 表示无法自动安装，只能打开下载页手动安装（如没有权限写入程序所在目录）。
type manualError string

func errManual(s string) error      { return manualError(s) }
func (e manualError) Error() string { return string(e) }

type guiConfig struct {
	SkipVersion string `json:"skip_version,omitempty"`
	// SvcPrompted 是已经自动提示过更新后台服务的窗口程序版本（每个版本只自动提示一次）
	SvcPrompted string `json:"svc_prompted,omitempty"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "MeshNet", "gui.json")
}

func newUpdater(g *gui) *updater {
	u := &updater{g: g, dismissed: map[string]bool{}, shown: map[string]bool{}, wake: make(chan struct{}, 1)}
	if p := configPath(); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			var c guiConfig
			if json.Unmarshal(b, &c) == nil {
				u.skip = c.SkipVersion
				u.svcPrompted = c.SvcPrompted
			}
		}
	}
	return u
}

func (u *updater) saveConfig() {
	p := configPath()
	if p == "" {
		return
	}
	u.mu.Lock()
	b, _ := json.MarshalIndent(guiConfig{SkipVersion: u.skip, SvcPrompted: u.svcPrompted}, "", "  ")
	u.mu.Unlock()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		log.Printf("保存设置失败: %v", err)
	}
}

func (u *updater) server() string {
	u.g.mu.Lock()
	st := u.g.st
	u.g.mu.Unlock()
	if st != nil && st.Server != "" {
		return st.Server
	}
	return client.DefaultServer
}

// check 立即检查一次；返回检查到的新版本（没有时为 nil）。
func (u *updater) check(ctx context.Context) (*update.Info, error) {
	info, err := update.Check(ctx, u.server(), version)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checked = time.Now()
	if err != nil {
		u.err = err.Error()
		return nil, err
	}
	u.err = ""
	u.info = info
	return info, nil
}

// promptLocked 判断是否应该向用户弹出更新提示。
func (u *updater) promptLocked() bool {
	i := u.info
	return i != nil && !u.dismissed[i.Version] && (i.Force || i.Version != u.skip)
}

func (u *updater) loop() {
	if !update.Valid(version) {
		return // 开发版本不检查
	}
	delay := updateFirstDelay
	for {
		select {
		case <-time.After(delay):
		case <-u.wake:
		}
		delay = updateInterval
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := u.check(ctx)
		cancel()
		if err != nil {
			log.Printf("检查更新失败: %v", err)
			delay = time.Hour
			continue
		}
		u.mu.Lock()
		pop := u.promptLocked() && !u.shown[u.info.Version]
		if pop {
			u.shown[u.info.Version] = true
		}
		u.mu.Unlock()
		u.g.refreshTray()
		if u.autoInstall() {
			continue
		}
		if pop {
			u.g.show() // 窗口里的页面看到 prompt=true 会弹出更新对话框
		}
	}
}

// autoInstall 在后台服务开启了自动更新时，静默安装新版本并重新打开窗口程序。返回是否开始了安装。
func (u *updater) autoInstall() bool {
	u.g.mu.Lock()
	st := u.g.st
	u.g.mu.Unlock()
	info := u.latest()
	if st == nil || !st.AutoUpdate || !update.Installable(info) {
		return false
	}
	u.mu.Lock()
	failed := u.autoFailed == info.Version
	u.mu.Unlock()
	if failed {
		return false
	}
	log.Printf("自动更新：安装 %s", info.Version)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := u.install(ctx, u.g.win.IsVisible()); err != nil {
		log.Printf("自动更新失败: %v", err)
		u.mu.Lock()
		u.autoFailed = info.Version
		u.mu.Unlock()
		return false
	}
	return true
}

// install 安装最新版本：先让后台服务更新自己（不需要管理员授权），再替换窗口程序并重新打开。
// 后台服务不能自动更新时（旧版本、前台运行），新窗口程序打开后会提示更新后台服务。
func (u *updater) install(ctx context.Context, show bool) error {
	info := u.latest()
	if info == nil {
		return errors.New("没有可用的更新")
	}
	if !update.Installable(info) {
		return errManual("这个版本没有适合本机的安装包")
	}
	u.mu.Lock()
	if u.installing {
		u.mu.Unlock()
		return errors.New("正在安装更新")
	}
	u.installing = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.installing = false
		u.mu.Unlock()
	}()

	u.g.mu.Lock()
	st := u.g.st
	u.g.mu.Unlock()
	if st != nil && st.CanInstall && update.Compare(st.Version, info.Version) < 0 {
		if _, err := u.g.lc.InstallUpdate(ctx); err != nil {
			log.Printf("后台服务安装更新失败: %v", err)
		}
	}
	relaunch, err := selfUpdate(ctx, u.server(), info)
	if err != nil {
		return err
	}
	log.Printf("已安装 %s，重新打开窗口程序", info.Version)
	go func() {
		time.Sleep(300 * time.Millisecond) // 先把结果返回给页面
		if err := relaunch(show); err != nil {
			log.Printf("重新打开窗口程序失败: %v", err)
		}
		u.g.app.Quit()
	}()
	return nil
}

// current 返回给窗口页面的更新状态。
func (u *updater) current() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]any{"version": version, "prompt": u.promptLocked(), "skipped": u.info != nil && u.info.Version == u.skip && !u.info.Force}
	if u.info != nil {
		out["update"] = u.info
		out["installable"] = update.Installable(u.info) && (runtime.GOOS == "darwin" || runtime.GOOS == "windows")
	}
	out["installing"] = u.installing
	return out
}

func (u *updater) latest() *update.Info {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.info
}

func (u *updater) download() error {
	info := u.latest()
	if info == nil {
		return errors.New("没有可用的更新")
	}
	link := info.URL
	if link == "" {
		link = info.PageURL
	}
	// 手动安装用 macOS 的拖拽安装镜像、Windows 的安装程序（自动更新用的是压缩包）；服务器上没有时仍下载压缩包
	var manual string
	switch runtime.GOOS {
	case "darwin":
		manual = "darwin-dmg"
	case "windows":
		manual = "windows-" + runtime.GOARCH + "-setup"
	}
	if manual != "" {
		if l := u.server() + "/download/latest/" + manual; downloadExists(l) {
			link = l
		}
	}
	return u.g.app.Browser.OpenURL(link)
}

// downloadExists 判断下载地址是否可用（服务器对 /download/latest/… 回复跳转）。
func downloadExists(link string) bool {
	c := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Head(link)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusOK
}

func (u *updater) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/update/check", func(w http.ResponseWriter, r *http.Request) {
		if !update.Valid(version) {
			writeErr(w, errors.New("开发版本（"+version+"）不检查更新"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		info, err := u.check(ctx)
		if err != nil {
			writeErr(w, err)
			return
		}
		u.mu.Lock()
		if info != nil {
			// 手动检查时即使之前点过“稍后”或“跳过”也要提示
			delete(u.dismissed, info.Version)
			u.shown[info.Version] = true
		}
		u.mu.Unlock()
		u.g.refreshTray()
		writeJSON(w, map[string]any{"update": info, "version": version})
	})
	mux.HandleFunc("POST /api/update/download", func(w http.ResponseWriter, r *http.Request) {
		if err := u.download(); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("POST /api/update/install", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		err := u.install(ctx, true)
		var me manualError
		switch {
		case errors.As(err, &me):
			// 不能自动安装：改为在浏览器中下载
			if derr := u.download(); derr != nil {
				writeErr(w, derr)
				return
			}
			writeJSON(w, map[string]any{"manual": true, "reason": me.Error()})
		case err != nil:
			writeErr(w, err)
		default:
			writeJSON(w, map[string]any{"restarting": true})
		}
	})
	mux.HandleFunc("POST /api/update/later", func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		if u.info != nil {
			u.dismissed[u.info.Version] = true
		}
		u.mu.Unlock()
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("POST /api/update/skip", func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		if u.info == nil || u.info.Force {
			u.mu.Unlock()
			writeErr(w, errors.New("这个版本不能跳过"))
			return
		}
		u.skip = u.info.Version
		u.mu.Unlock()
		u.saveConfig()
		u.g.refreshTray()
		writeJSON(w, map[string]any{})
	})
}
