// meshnet-gui 是 MeshNet 的桌面客户端：系统托盘 + 独立窗口。
// 它本身不建立网络连接，只通过本地接口控制后台服务（meshnet install 安装的系统服务）。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/ui"
)

var version = "dev"

//go:embed web
var webFS embed.FS

type gui struct {
	app  *application.App
	win  *application.WebviewWindow
	tray *application.SystemTray
	menu *application.Menu
	lc   *client.LocalClient

	mu   sync.Mutex
	st   *client.Status
	err  error
	sig  string // 上次构建托盘菜单时的状态摘要，没变就不重建
	icon string
	upd  *updater

	shownPopup map[int64]bool // 已经为之打开过窗口的强制公告

	checkNow  bool // 托盘菜单点了“检查更新”：窗口页面下次刷新时执行检查并显示结果
	askLogout bool // 托盘菜单点了“退出登录”：窗口页面下次刷新时请用户确认

	// 后台服务没有运行时，startService 的结果（Windows）："starting"、"stopped" 或 ""（没有安装）
	svcState string
	svcErr   string
}

func main() {
	// 打包脚本用：生成 macOS 应用图标
	if len(os.Args) == 3 && os.Args[1] == "--write-iconset" {
		if err := writeIconset(os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	// 自动更新后由旧进程启动：等旧进程退出后再运行（单实例）
	showWindow := false
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--show":
			showWindow = true
		case "--wait-pid":
			if i+1 < len(os.Args) {
				if pid, err := strconv.Atoi(os.Args[i+1]); err == nil {
					waitPID(pid)
				}
				i++
			}
		}
	}
	cleanupOld()

	g := &gui{lc: &client.LocalClient{}}
	web, _ := fs.Sub(webFS, "web")

	mux := http.NewServeMux()
	g.upd = newUpdater(g)
	g.routes(mux)
	g.upd.routes(mux)
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServerFS(ui.Assets)))
	mux.Handle("/", http.FileServerFS(web))
	var handler http.Handler = mux
	if os.Getenv("MESHNET_GUI_DEBUG") != "" {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("%s %s", r.Method, r.URL.Path)
			mux.ServeHTTP(w, r)
		})
	}

	g.app = application.New(application.Options{
		Name:        "MeshNet",
		Description: "MeshNet 虚拟局域网",
		Assets:      application.AssetOptions{Handler: handler, DisableLogging: true},
		Mac:         application.MacOptions{ActivationPolicy: application.ActivationPolicyAccessory},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "net.meshnet.gui",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { g.show() },
		},
	})

	g.win = g.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "main",
		Title:            "MeshNet",
		Width:            840,
		Height:           620,
		MinWidth:         460,
		MinHeight:        380,
		Hidden:           true,
		URL:              "/",
		BackgroundColour: application.NewRGB(0xF5, 0xF8, 0xFE),
	})
	// 关闭窗口只是隐藏，程序继续留在托盘里
	g.win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		g.win.Hide()
		e.Cancel()
	})

	g.menu = g.app.NewMenu()
	g.tray = g.app.SystemTray.New()
	g.tray.SetTooltip("MeshNet")
	g.setIcon("off")
	g.tray.SetMenu(g.menu)
	g.buildMenu(nil, client.ErrNotRunning)
	// Windows 上左键单击打开窗口，右键弹菜单；macOS 单击就弹菜单
	if runtime.GOOS == "windows" {
		g.tray.OnClick(g.show)
	}

	// 托盘初始化完成后才开始刷新；后台服务还没装、没登录时直接打开窗口引导用户
	g.app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go func() {
			st, err := g.fetch()
			if err != nil || st.State == "needs_login" || showWindow {
				g.show()
			}
			go g.upd.loop()
			g.poll()
		}()
	})

	if err := g.app.Run(); err != nil {
		log.Fatal(err)
	}
}

func (g *gui) show() {
	application.InvokeAsync(func() {
		g.win.Show()
		g.win.UnMinimise()
		g.win.Focus()
	})
}

func (g *gui) fetch() (*client.Status, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := g.lc.Status(ctx)
	g.mu.Lock()
	g.st, g.err = st, err
	g.mu.Unlock()
	return st, err
}

// ensureService 在后台服务没有运行时尝试启动它（窗口隐藏在托盘时也要做：
// 自动更新后服务没有自己起来的话，远程使用这台电脑的人会就此失联）。
func (g *gui) ensureService(err error) {
	state, serr := "", ""
	if errors.Is(err, client.ErrNotRunning) {
		s, e := startService()
		state = s
		if e != nil {
			serr = e.Error()
		}
	}
	g.mu.Lock()
	changed := g.svcState != state
	g.svcState, g.svcErr = state, serr
	g.mu.Unlock()
	if changed && state == "starting" {
		log.Printf("后台服务没有运行，已尝试启动")
	}
}

// poll 定期刷新托盘图标和菜单。
func (g *gui) poll() {
	for {
		st, err := g.fetch()
		g.updateTray(st, err)
		g.showPopups(st, err)
		g.syncService(st)
		g.ensureService(err)
		time.Sleep(2 * time.Second)
	}
}

// showPopups 有新的强制公告时打开窗口（页面负责弹窗显示，用户确认后标记已读），每条只打开一次。
func (g *gui) showPopups(st *client.Status, err error) {
	if err != nil || st == nil || len(st.Popups) == 0 {
		return
	}
	g.mu.Lock()
	if g.shownPopup == nil {
		g.shownPopup = map[int64]bool{}
	}
	fresh := false
	for _, m := range st.Popups {
		if !g.shownPopup[m.ID] {
			g.shownPopup[m.ID], fresh = true, true
		}
	}
	g.mu.Unlock()
	if fresh {
		g.show()
	}
}

func (g *gui) setIcon(state string) {
	if g.icon == state {
		return
	}
	g.icon = state
	if runtime.GOOS == "darwin" {
		g.tray.SetTemplateIcon(templateIcon(state == "on"))
	} else {
		g.tray.SetIcon(colorIcon(state))
	}
}

func (g *gui) updateTray(st *client.Status, err error) {
	state, tip := "off", "MeshNet：后台服务未运行"
	if err == nil {
		switch st.State {
		case "running":
			online := 0
			for _, p := range st.Peers {
				if p.Online {
					online++
				}
			}
			state, tip = "on", fmt.Sprintf("MeshNet：已连接  %v\n%d 台设备在线", st.Self.IP, online)
		case "starting", "logging_in":
			state, tip = "wait", "MeshNet："+stateText(st)
		default:
			tip = "MeshNet：" + stateText(st)
		}
	}
	g.setIcon(state)
	g.tray.SetTooltip(tip)
	g.buildMenu(st, err)
}

func stateText(st *client.Status) string {
	switch st.State {
	case "running":
		return "已连接"
	case "starting":
		if st.Error != "" {
			return "连接失败，自动重试中"
		}
		return "正在连接"
	case "stopped":
		return "已断开"
	case "logging_in":
		return "等待浏览器批准"
	case "needs_login":
		return "未登录"
	}
	return st.State
}

// menuSig 汇总菜单里用到的字段，用来判断是否需要重建菜单（重建会让打开中的菜单闪一下）。
func (g *gui) menuSig(st *client.Status, err error) string {
	upd := ""
	if i := g.upd.latest(); i != nil {
		upd = i.Version
	}
	if err != nil {
		return "err|" + upd
	}
	var b strings.Builder
	b.WriteString(upd + "|")
	fmt.Fprintf(&b, "%s|%s|%s|%v|%s", st.State, st.Error, st.User, st.Self.IP, st.DNSName)
	for _, p := range st.Peers {
		fmt.Fprintf(&b, "|%s,%v,%s,%v", p.Name, p.IP, p.Path, p.Online)
	}
	return b.String()
}

func (g *gui) buildMenu(st *client.Status, err error) {
	sig := g.menuSig(st, err)
	g.mu.Lock()
	if sig == g.sig {
		g.mu.Unlock()
		return
	}
	g.sig = sig
	g.mu.Unlock()

	m := g.menu
	m.Clear()
	if info := g.upd.latest(); info != nil {
		m.Add("下载新版本 " + info.Version + "…").OnClick(func(*application.Context) {
			if err := g.upd.download(); err != nil {
				log.Printf("打开下载地址失败: %v", err)
			}
		})
		m.AddSeparator()
	}
	if err != nil {
		m.Add("后台服务未运行").SetEnabled(false)
		m.AddSeparator()
		m.Add("打开 MeshNet…").OnClick(func(*application.Context) { g.show() })
	} else {
		m.Add(stateText(st)).SetEnabled(false)
		if st.State == "running" {
			self := fmt.Sprintf("本机  %s  %v", st.Self.Name, st.Self.IP)
			ip := st.Self.IP.String()
			m.Add(self).OnClick(func(*application.Context) { g.copy(ip) })
			if len(st.Peers) > 0 {
				sub := m.AddSubmenu("设备")
				for _, p := range st.Peers {
					label := fmt.Sprintf("%s  %v  %s", p.Name, p.IP, pathText(p))
					ip := p.IP.String()
					sub.Add(label).OnClick(func(*application.Context) { g.copy(ip) })
				}
			}
		}
		m.AddSeparator()
		switch st.State {
		case "running", "starting":
			m.Add("断开").OnClick(g.action(func(ctx context.Context) error { return g.lc.Down(ctx) }))
		case "stopped":
			m.Add("连接").OnClick(g.action(func(ctx context.Context) error { return g.lc.Up(ctx) }))
		case "needs_login", "logging_in":
			m.Add("在浏览器中登录…").OnClick(g.action(g.login))
		}
		m.Add("打开 MeshNet…").OnClick(func(*application.Context) { g.show() })
		if st.Server != "" {
			panel := strings.TrimRight(st.Server, "/") + "/user/"
			m.Add("网页面板").OnClick(func(*application.Context) { g.app.Browser.OpenURL(panel) })
		}
		if st.State != "needs_login" && st.State != "logging_in" {
			m.Add("退出登录 / 切换账号…").OnClick(func(*application.Context) {
				g.mu.Lock()
				g.askLogout = true
				g.mu.Unlock()
				g.show()
			})
		}
	}
	m.AddSeparator()
	m.Add("问题反馈…").OnClick(func(*application.Context) { g.app.Browser.OpenURL(protocol.FeedbackURL) })
	m.Add("检查更新…").OnClick(func(*application.Context) {
		g.mu.Lock()
		g.checkNow = true
		g.mu.Unlock()
		g.show()
	})
	m.Add("退出 MeshNet 窗口").OnClick(func(*application.Context) { g.app.Quit() })
	m.Update()
}

func pathText(p client.PeerInfo) string {
	switch p.Path {
	case "direct":
		if p.LatencyMs > 0 {
			return fmt.Sprintf("直连 %.0f ms", p.LatencyMs)
		}
		return "直连"
	case "relay":
		return "中继"
	}
	return "离线"
}

func (g *gui) action(f func(context.Context) error) func(*application.Context) {
	return func(*application.Context) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := f(ctx); err != nil {
				log.Printf("操作失败: %v", err)
				g.show()
			}
			st, err := g.fetch()
			g.updateTray(st, err)
		}()
	}
}

func (g *gui) login(ctx context.Context) error {
	ap, err := g.lc.Login(ctx, "")
	if err != nil {
		return err
	}
	if ap != nil && ap.URL != "" {
		return g.app.Browser.OpenURL(ap.URL)
	}
	return nil
}

func (g *gui) copy(text string) {
	g.app.Clipboard.SetText(text)
}

// ---------- 窗口里网页调用的接口 ----------

func (g *gui) routes(mux *http.ServeMux) {
	simple := func(f func(context.Context) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			if err := f(ctx); err != nil {
				writeErr(w, err)
				return
			}
			go func() { st, err := g.fetch(); g.updateTray(st, err) }()
			writeJSON(w, map[string]any{})
		}
	}
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := g.fetch()
		if err != nil {
			if errors.Is(err, client.ErrNotRunning) {
				g.mu.Lock()
				svcState, svcErr := g.svcState, g.svcErr
				g.mu.Unlock()
				writeJSON(w, map[string]any{"running": false, "server": client.DefaultServer, "app": g.appState(),
					"service": svcState, "service_error": svcErr})
				return
			}
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"running": true, "status": st, "app": g.appState()})
	})
	// 网络诊断：逐项检查并给出建议，text 是可以复制给管理员的纯文本报告
	mux.HandleFunc("GET /api/doctor", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		rep := client.Diagnose(ctx, g.lc, nil)
		writeJSON(w, map[string]any{"report": rep, "text": rep.Text()})
	})
	mux.HandleFunc("POST /api/up", simple(func(ctx context.Context) error { return g.lc.Up(ctx) }))
	mux.HandleFunc("POST /api/down", simple(func(ctx context.Context) error { return g.lc.Down(ctx) }))
	mux.HandleFunc("POST /api/logout", simple(func(ctx context.Context) error { return g.lc.Logout(ctx) }))
	mux.HandleFunc("POST /api/login", simple(g.login))
	mux.HandleFunc("POST /api/install", simple(func(context.Context) error { return installService() }))
	mux.HandleFunc("POST /api/prefs", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Advertise string `json:"advertise"`
			Accept    bool   `json:"accept"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeErr(w, errors.New("请求格式错误"))
			return
		}
		routes, err := protocol.ParseRoutes(req.Advertise, netip.Prefix{})
		if err != nil {
			writeErr(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		st, err := g.lc.SetPrefs(ctx, client.Prefs{AdvertiseRoutes: &routes, AcceptRoutes: &req.Accept})
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"status": st})
	})
	mux.HandleFunc("POST /api/autoupdate", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeErr(w, errors.New("请求格式错误"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		st, err := g.lc.SetPrefs(ctx, client.Prefs{AutoUpdate: &req.Enabled})
		if err != nil {
			writeErr(w, err)
			return
		}
		g.mu.Lock()
		g.st = st
		g.mu.Unlock()
		if req.Enabled {
			go g.upd.autoInstall()
		}
		writeJSON(w, map[string]any{"status": st})
	})
	// 消息中心、延迟检测：转发给后台服务的本地接口
	mux.HandleFunc("GET /api/messages", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		resp, err := g.lc.Messages(ctx)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("POST /api/messages/read", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.MessagesReadRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeErr(w, errors.New("请求格式错误"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		resp, err := g.lc.MarkRead(ctx, req.IDs)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("GET /api/links", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		resp, err := g.lc.Links(ctx)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("POST /api/ping", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Peer  string `json:"peer"`
			Count int    `json:"count"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Peer == "" {
			writeErr(w, errors.New("请指定要检测的设备"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		res, err := g.lc.Ping(ctx, req.Peer, req.Count)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("POST /api/copy", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Text string }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Text == "" {
			writeErr(w, errors.New("没有要复制的内容"))
			return
		}
		g.copy(req.Text)
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ URL string }
		json.NewDecoder(r.Body).Decode(&req)
		u, err := url.Parse(req.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			writeErr(w, errors.New("无效的网址"))
			return
		}
		if err := g.app.Browser.OpenURL(u.String()); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("GET /api/autostart", func(w http.ResponseWriter, r *http.Request) {
		on, err := g.app.Autostart.IsEnabled()
		writeJSON(w, map[string]any{"supported": err == nil, "enabled": on})
	})
	mux.HandleFunc("POST /api/autostart", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Enabled bool }
		json.NewDecoder(r.Body).Decode(&req)
		var err error
		if req.Enabled {
			err = g.app.Autostart.Enable()
		} else {
			err = g.app.Autostart.Disable()
		}
		if err != nil {
			writeErr(w, fmt.Errorf("设置自动启动失败: %w", err))
			return
		}
		writeJSON(w, map[string]any{})
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// cliPath 找到与 GUI 放在一起的命令行程序（macOS 在 .app 的 Contents/MacOS 里）。
func cliPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	name := "meshnet"
	if runtime.GOOS == "windows" {
		name = "meshnet.exe"
	}
	p := filepath.Join(filepath.Dir(exe), name)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("找不到 %s（应与 MeshNet 窗口程序放在同一目录）", name)
	}
	return p, nil
}

// refreshTray 立即按当前状态重建托盘菜单（更新状态变化时调用）。
func (g *gui) refreshTray() {
	g.mu.Lock()
	g.sig = ""
	st, err := g.st, g.err
	g.mu.Unlock()
	if st == nil && err == nil {
		err = client.ErrNotRunning
	}
	g.updateTray(st, err)
}

// appState 是窗口程序自身的信息：版本、更新提示，以及是否需要立即检查更新。
func (g *gui) appState() map[string]any {
	a := g.upd.current()
	a["os"] = runtime.GOOS
	g.mu.Lock()
	a["check_now"] = g.checkNow
	a["ask_logout"] = g.askLogout
	g.checkNow, g.askLogout = false, false
	g.mu.Unlock()
	return a
}
