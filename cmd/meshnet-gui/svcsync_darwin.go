package main

import (
	"log"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/update"
)

// 手动安装新版（把新的 MeshNet.app 拖进“应用程序”替换旧版）后，后台服务还是旧程序。
// 窗口程序发现后台服务比自己旧并持续一段时间（避开应用内更新时服务正在重启的那几秒），
// 就用 .app 自带的 meshnet 重新安装后台服务。每个版本只自动弹一次管理员授权，
// 用户取消后窗口里的“更新后台服务”按钮仍然可用。

const svcSyncDelay = 20 * time.Second

// svcInstall 安装后台服务（测试时替换掉）。
var svcInstall = installServicePrompt

var svcSync struct {
	sync.Mutex
	since time.Time // 开始发现版本不一致的时间
	busy  bool
}

// serviceOutdated 判断后台服务是否比窗口程序旧（开发版本不比较）。
func serviceOutdated(st *client.Status) bool {
	return st != nil && update.Valid(version) && update.Valid(st.Version) && update.Compare(st.Version, version) < 0
}

func (g *gui) syncService(st *client.Status) {
	svcSync.Lock()
	defer svcSync.Unlock()
	if !serviceOutdated(st) {
		svcSync.since = time.Time{}
		return
	}
	if svcSync.busy {
		return
	}
	if svcSync.since.IsZero() {
		svcSync.since = time.Now()
		return
	}
	if time.Since(svcSync.since) < svcSyncDelay {
		return
	}
	u := g.upd
	u.mu.Lock()
	done := u.svcPrompted == version || u.installing
	if !done {
		u.svcPrompted = version
	}
	u.mu.Unlock()
	if done {
		return
	}
	u.saveConfig()
	svcSync.busy = true
	old := st.Version
	go func() {
		defer func() {
			svcSync.Lock()
			svcSync.busy = false
			svcSync.Unlock()
		}()
		log.Printf("后台服务 %s 比窗口程序 %s 旧，用自带的程序更新后台服务", old, version)
		if err := svcInstall("MeshNet 已更新到 " + version + "，需要同时更新后台服务（当前 " + old + "）。"); err != nil {
			log.Printf("更新后台服务: %v", err)
			return
		}
		g.refreshTray()
	}()
}
