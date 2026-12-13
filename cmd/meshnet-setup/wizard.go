package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"sync"

	"github.com/5ibug/meshnet/internal/ui"
)

// 安装向导：窗口里的网页通过下面的接口驱动安装 / 卸载，界面在 web/ 目录。
//
//	GET  /api/info    安装还是卸载、版本、已安装的版本、安装位置
//	POST /api/run     开始安装（{"desktop": true} 创建桌面快捷方式）或卸载
//	GET  /api/state   进度：当前步骤、是否完成、错误、提示
//	POST /api/finish  完成（{"launch": true} 打开 MeshNet）并退出
//	POST /api/cancel  退出（安装进行中时拒绝）

//go:embed web
var webFS embed.FS

// setupInfo 是欢迎页显示的信息。
type setupInfo struct {
	Mode      string `json:"mode"` // install / uninstall
	Version   string `json:"version"`
	Installed string `json:"installed,omitempty"` // 已安装的版本
	Dir       string `json:"dir"`
}

type installOptions struct {
	Desktop bool `json:"desktop"`
}

// result 是安装 / 卸载完成后要告诉用户的事。
type result struct {
	Warnings []string `json:"warnings,omitempty"`
	OldDirs  []string `json:"old_dirs,omitempty"` // 不再使用的旧版本文件夹
}

// 步骤（界面按这些 ID 显示进度）
const (
	stepClose    = "close"
	stepFiles    = "files"
	stepShortcut = "shortcuts"
	stepService  = "service"
)

// backend 是真正执行安装的部分（Windows 上的实现见 main_windows.go，测试里用假的）。
type backend interface {
	info() setupInfo
	install(opts installOptions, step func(string)) (result, error)
	uninstall(step func(string)) (result, error)
	launch()
}

type wizard struct {
	b    backend
	quit func() // 关闭窗口、退出程序

	mu      sync.Mutex
	running bool
	started bool
	done    bool
	step    string
	err     string
	res     result
}

type wizardState struct {
	Running bool   `json:"running"`
	Done    bool   `json:"done"`
	Step    string `json:"step,omitempty"`
	Error   string `json:"error,omitempty"`
	result
}

func newWizard(b backend, quit func()) *wizard { return &wizard{b: b, quit: quit} }

// busy 表示安装或卸载正在进行（此时不能关闭窗口）。
func (z *wizard) busy() bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.running
}

func (z *wizard) state() wizardState {
	z.mu.Lock()
	defer z.mu.Unlock()
	return wizardState{Running: z.running, Done: z.done, Step: z.step, Error: z.err, result: z.res}
}

func (z *wizard) setStep(s string) {
	z.mu.Lock()
	z.step = s
	z.mu.Unlock()
}

func (z *wizard) run(opts installOptions) error {
	z.mu.Lock()
	if z.started {
		z.mu.Unlock()
		return errors.New("已经开始了")
	}
	z.started, z.running = true, true
	z.mu.Unlock()
	go func() {
		var res result
		var err error
		if z.b.info().Mode == "uninstall" {
			res, err = z.b.uninstall(z.setStep)
		} else {
			res, err = z.b.install(opts, z.setStep)
		}
		z.mu.Lock()
		z.running, z.done, z.res = false, true, res
		if err != nil {
			z.err = err.Error()
		}
		z.mu.Unlock()
	}()
	return nil
}

func (z *wizard) handler() http.Handler {
	web, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServerFS(ui.Assets)))
	mux.Handle("/", http.FileServerFS(web))
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, z.b.info())
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, z.state())
	})
	mux.HandleFunc("POST /api/run", func(w http.ResponseWriter, r *http.Request) {
		var opts installOptions
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&opts)
		if err := z.run(opts); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/finish", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Launch bool `json:"launch"`
		}
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
		st := z.state()
		if st.Running {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "正在进行，请稍候"})
			return
		}
		if req.Launch && st.Done && st.Error == "" && z.b.info().Mode == "install" {
			z.b.launch()
		}
		w.WriteHeader(http.StatusNoContent)
		go z.quit()
	})
	mux.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		if z.busy() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "正在进行，请稍候"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		go z.quit()
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
