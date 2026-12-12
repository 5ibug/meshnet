package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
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
}

type guiConfig struct {
	SkipVersion string `json:"skip_version,omitempty"`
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
	b, _ := json.MarshalIndent(guiConfig{SkipVersion: u.skip}, "", "  ")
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
		if pop {
			u.g.show() // 窗口里的页面看到 prompt=true 会弹出更新对话框
		}
	}
}

// current 返回给窗口页面的更新状态。
func (u *updater) current() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]any{"version": version, "prompt": u.promptLocked(), "skipped": u.info != nil && u.info.Version == u.skip && !u.info.Force}
	if u.info != nil {
		out["update"] = u.info
	}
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
	return u.g.app.Browser.OpenURL(link)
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
