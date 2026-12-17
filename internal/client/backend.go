package client

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/update"
)

// Backend 是常驻的客户端：维护连接（断线重连）、提供本地接口，
// 让命令行、TUI、GUI 可以查询状态以及登录、连接、断开、注销。
//
// 前台运行的 meshnet up 和系统服务都使用它。
type Backend struct {
	o       Options
	started time.Time

	mu        sync.Mutex
	eng       *engine
	runCancel context.CancelFunc // 取消当前连接
	lastErr   string
	auth      *AuthPrompt // 正在进行的浏览器授权
	authStop  context.CancelFunc
	wake      chan struct{}
	token     string // 本地接口令牌（TCP 监听时使用）
	upd       *update.Info

	// 自动安装更新
	installFn     func(ctx context.Context, server string, info *update.Info) error
	installing    string      // 正在安装的版本
	installErr    string      // 上次安装失败的原因
	failedVersion string      // 自动安装失败过的版本（不再自动重试）
	restarting    bool        // 已安装新版本，Run 返回 ErrRestart
	exitTimer     *time.Timer // 安装新版本后限时退出（见 install）
	quit          context.CancelFunc

	paused int // 大于 0 时不自动连接（注销过程中：令牌还没清除，不能让连接循环立即重连）
}

// AuthPrompt 是浏览器授权登录需要用户完成的操作。
type AuthPrompt struct {
	URL  string `json:"url"`
	Code string `json:"code"`
}

const localTokenHeader = "X-MeshNet-Local-Token"

// retryInterval 是连接失败后重试的间隔。
const retryInterval = 10 * time.Second

func NewBackend(o Options) *Backend {
	if o.MTU == 0 {
		o.MTU = DefaultMTU
	}
	b := &Backend{o: o, started: time.Now(), wake: make(chan struct{}, 1)}
	b.installFn = b.installBinary
	return b
}

func (b *Backend) logf(f string, a ...any) { b.o.logf(f, a...) }

func (b *Backend) poke() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Run 提供本地接口并保持连接，直到 ctx 结束。
// 安装了新版本时返回 ErrRestart，调用者应退出进程，由服务管理器重新启动。
func (b *Backend) Run(ctx context.Context) error {
	ctx, quit := context.WithCancel(ctx)
	defer quit()
	b.mu.Lock()
	b.quit = quit
	b.mu.Unlock()
	err := b.run(ctx)
	b.mu.Lock()
	restarting := b.restarting
	if b.exitTimer != nil {
		b.exitTimer.Stop()
	}
	b.mu.Unlock()
	if restarting {
		return ErrRestart
	}
	return err
}

func (b *Backend) run(ctx context.Context) error {
	b.cleanupOld()
	if b.o.LocalAPI != "" {
		if err := b.serve(ctx, b.o.LocalAPI); err != nil {
			return fmt.Errorf("本地接口启动失败: %w", err)
		}
	}
	go b.updateLoop(ctx)
	waitingLogged := false
	recheck := false // 上一次因令牌失效立即重连过（避免中继误报 401 时反复立即重连）
	for {
		st, err := LoadState(b.o.StatePath)
		run := false
		switch {
		case err != nil:
			b.setErr("读取状态文件失败: " + err.Error())
		case st.Token == "":
			if !waitingLogged {
				b.logf("本设备尚未登录，等待登录")
				waitingLogged = true
			}
		case st.Disconnected:
		case b.isPaused():
		default:
			run, waitingLogged = true, false
		}
		if run {
			rctx, cancel := context.WithCancel(ctx)
			b.mu.Lock()
			b.runCancel = cancel
			b.mu.Unlock()
			o := b.o
			// 登录参数只用于 Login；连接时只使用已保存的令牌
			o.ServerURL, o.User, o.Password, o.ShowAuth, o.PromptPassword = "", "", "", nil, nil
			o.onEngine = b.setEngine
			err := Run(rctx, o)
			stopped := rctx.Err() != nil // 被 Down / Logout / 退出取消
			cancel()
			b.mu.Lock()
			b.runCancel = nil
			b.mu.Unlock()
			if ctx.Err() != nil {
				return nil
			}
			if stopped {
				continue
			}
			if errors.Is(err, errReconfigure) {
				continue // 虚拟 IP 变了：立即用新地址重新连接
			}
			again := recheck
			recheck = false
			if errors.Is(err, ErrUnauthorized) && !errors.Is(err, errRemoved) && !again {
				// 连接中途令牌失效（长轮询、上报或中继认证返回 401）：立即重新连接，
				// 由 Run 向控制面确认，确实失效时清除令牌，状态变为 needs_login
				b.setErr(err.Error())
				b.logf("%v，正在向服务器确认", err)
				recheck = true
				continue
			}
			if err != nil {
				b.setErr(err.Error())
				if errors.Is(err, errRemoved) {
					b.logf("%v", err)
				} else {
					b.logf("连接中断: %v，%v 后重试", err, retryInterval)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-b.wake:
		case <-time.After(retryInterval):
		}
	}
}

func (b *Backend) isPaused() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paused > 0
}

// pause 暂停自动连接，返回恢复的函数。
func (b *Backend) pause() (resume func()) {
	b.mu.Lock()
	b.paused++
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.paused--
		b.mu.Unlock()
		b.poke()
	}
}

// NetworkChanged 通知网络发生了变化（例如 Android 的 ConnectivityManager 回调：切换 Wi-Fi / 移动数据），
// 立即重建连接，不必等定期检测。可以在任意 goroutine 中反复调用，短时间内的多次调用会合并；
// 未连接时只是让等待中的重试立即进行。
func (b *Backend) NetworkChanged() {
	b.mu.Lock()
	e := b.eng
	b.mu.Unlock()
	if e != nil {
		e.networkChanged()
	} else {
		b.poke()
	}
}

func (b *Backend) setEngine(e *engine) {
	b.mu.Lock()
	b.eng = e
	if e != nil {
		b.lastErr = ""
	}
	b.mu.Unlock()
}

func (b *Backend) setErr(s string) {
	b.mu.Lock()
	b.lastErr = s
	b.mu.Unlock()
}

// Status 返回当前状态。
func (b *Backend) Status() *Status {
	st, _ := LoadState(b.o.StatePath)
	if st == nil {
		st = &State{}
	}
	b.mu.Lock()
	eng, auth, lastErr := b.eng, b.auth, b.lastErr
	b.mu.Unlock()

	var s *Status
	if eng != nil {
		s = eng.Status()
	} else {
		s = &Status{Server: st.Server, User: st.User, Version: b.o.Version, Started: b.started, Endpoints: []string{}, Peers: []PeerInfo{}}
		if s.Server == "" {
			s.Server = DefaultServer
		}
	}
	switch {
	case auth != nil:
		s.State, s.AuthURL, s.AuthCode = "logging_in", auth.URL, auth.Code
	case st.Token == "":
		s.State = "needs_login"
	case st.Disconnected:
		s.State = "stopped"
	case eng == nil:
		s.State = "starting"
	default:
		s.State = "running"
	}
	s.Error = lastErr
	s.FeedbackURL = protocol.FeedbackURL
	b.mu.Lock()
	s.Update = b.upd
	s.Installing, s.InstallError = b.installing, b.installErr
	b.mu.Unlock()
	s.AutoUpdate = st.AutoUpdate
	s.CanInstall = b.canInstall()
	return s
}

// updateInterval 是检查新版本的间隔；updateFirstDelay 是启动后第一次检查前的等待（先让连接建立起来）。
const updateInterval = 6 * time.Hour

var updateFirstDelay = 30 * time.Second

// updateLoop 定期向服务端检查新版本，结果放在状态的 Update 字段里（命令行、终端界面据此提示）。
func (b *Backend) updateLoop(ctx context.Context) {
	if !update.Valid(b.o.Version) {
		return // 开发版本不检查
	}
	delay := updateFirstDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = updateInterval
		server := DefaultServer
		if st, err := LoadState(b.o.StatePath); err == nil && st.Server != "" {
			server = st.Server
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		info, err := update.Check(cctx, server, b.o.Version)
		cancel()
		if err != nil {
			b.logf("检查更新失败: %v", err)
			delay = time.Hour
			continue
		}
		b.mu.Lock()
		changed := (b.upd == nil) != (info == nil) || (info != nil && b.upd.Version != info.Version)
		b.upd = info
		b.mu.Unlock()
		if changed && info != nil {
			b.logf("发现新版本 %s（当前 %s）：%s", info.Version, b.o.Version, info.PageURL)
		}
		if info != nil {
			b.autoInstall(ctx, info)
		}
	}
}

// Up 清除"已断开"标记并立即连接。
func (b *Backend) Up() error {
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return err
	}
	if st.Token == "" {
		return errors.New("尚未登录")
	}
	if st.Disconnected {
		st.Disconnected = false
		if err := st.Save(b.o.StatePath); err != nil {
			return err
		}
	}
	b.setErr("")
	b.poke()
	return nil
}

// Prefs 是可以在运行中修改的设置（子网路由）。字段为 nil 表示不修改。
type Prefs struct {
	AdvertiseRoutes *[]netip.Prefix `json:"advertise_routes,omitempty"`
	AcceptRoutes    *bool           `json:"accept_routes,omitempty"`
	AutoUpdate      *bool           `json:"auto_update,omitempty"`
}

// UnmarshalJSON 把显式的 "advertise_routes": null 当作清空子网路由。
// 旧版命令行和桌面客户端清空网段时发送的就是 null，按默认规则会被当成"不修改"，导致网段删不掉。
func (p *Prefs) UnmarshalJSON(b []byte) error {
	type plain Prefs
	if err := json.Unmarshal(b, (*plain)(p)); err != nil {
		return err
	}
	if p.AdvertiseRoutes == nil {
		var raw map[string]json.RawMessage
		if json.Unmarshal(b, &raw) == nil {
			if _, ok := raw["advertise_routes"]; ok {
				p.AdvertiseRoutes = &[]netip.Prefix{}
			}
		}
	}
	return nil
}

// SetPrefs 修改设置：保存到状态文件，正在连接时立即生效。
func (b *Backend) SetPrefs(p Prefs) error {
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return err
	}
	if p.AdvertiseRoutes != nil {
		mesh := netip.Prefix{}
		b.mu.Lock()
		if b.eng != nil {
			if nm := b.eng.netMap(); nm != nil {
				mesh = nm.Prefix
			}
		}
		b.mu.Unlock()
		routes, err := protocol.NormalizeRoutes(*p.AdvertiseRoutes, mesh)
		if err != nil {
			return err
		}
		st.AdvertiseRoutes = routes
	}
	if p.AcceptRoutes != nil {
		st.NoAcceptRoutes = !*p.AcceptRoutes
	}
	if p.AutoUpdate != nil {
		if *p.AutoUpdate && !b.canInstall() {
			return errors.New("只有后台服务可以自动安装更新")
		}
		st.AutoUpdate = *p.AutoUpdate
	}
	if err := st.Save(b.o.StatePath); err != nil {
		return err
	}
	b.mu.Lock()
	eng := b.eng
	b.mu.Unlock()
	if eng != nil {
		eng.setPrefs(st.AdvertiseRoutes, !st.NoAcceptRoutes)
	}
	if p.AutoUpdate != nil {
		if st.AutoUpdate {
			b.logf("已开启自动更新")
			b.mu.Lock()
			upd := b.upd
			b.failedVersion = ""
			b.mu.Unlock()
			if upd != nil {
				go b.autoInstall(context.Background(), upd)
			}
		} else {
			b.logf("已关闭自动更新")
		}
	}
	if p.AdvertiseRoutes != nil {
		if len(st.AdvertiseRoutes) > 0 {
			b.logf("子网路由：申请转发 %s（需要在网页上批准）", protocol.FormatRoutes(st.AdvertiseRoutes))
		} else {
			b.logf("子网路由：不再申请转发")
		}
	}
	return nil
}

// Down 断开连接，并记住"已断开"，重启后也不自动连接。
func (b *Backend) Down() error {
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return err
	}
	st.Disconnected = true
	if err := st.Save(b.o.StatePath); err != nil {
		return err
	}
	b.stopRun()
	b.logf("已断开连接")
	return nil
}

func (b *Backend) stopRun() {
	b.mu.Lock()
	cancel := b.runCancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// 等待引擎退出（最多 10 秒）
	for i := 0; i < 100; i++ {
		b.mu.Lock()
		e := b.eng
		b.mu.Unlock()
		if e == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Logout 断开并注销本设备（从网络中移除）。
func (b *Backend) Logout(ctx context.Context) error {
	b.mu.Lock()
	if b.authStop != nil {
		b.authStop()
	}
	b.mu.Unlock()
	defer b.pause()()
	b.stopRun()
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return err
	}
	if st.Token != "" {
		lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := Logout(lctx, st.Server, st.Token); err != nil && !errors.Is(err, ErrUnauthorized) {
			b.logf("通知服务器注销失败（本机仍会退出登录）: %v", err)
		}
	}
	st.Token, st.Disconnected = "", false
	if err := st.Save(b.o.StatePath); err != nil {
		return err
	}
	b.logf("已注销本设备")
	b.poke()
	return nil
}

// Login 发起浏览器授权登录，返回网址与授权码；用户批准后自动保存登录状态并连接。
// server 不为空且与已保存的不同时切换服务器。
func (b *Backend) Login(server string) (*AuthPrompt, error) {
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return nil, err
	}
	if st.Token != "" && (server == "" || server == st.Server) {
		return nil, errors.New("已经登录：账号 " + st.User + "。要换账号请先注销")
	}
	b.mu.Lock()
	if b.auth != nil {
		ap := *b.auth
		b.mu.Unlock()
		return &ap, nil
	}
	if b.authStop != nil {
		b.authStop() // 取消尚未拿到网址的旧请求
	}
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	b.authStop = cancel
	b.mu.Unlock()

	if server != "" && server != st.Server {
		b.stopRun() // 切换服务器：先断开旧连接
	}
	ready := make(chan *AuthPrompt, 1)
	o := b.o
	o.ServerURL, o.User, o.Password, o.PromptPassword = server, "", "", nil
	o.ShowAuth = func(url, code string) {
		ap := &AuthPrompt{URL: url, Code: code}
		b.mu.Lock()
		b.auth = ap
		b.mu.Unlock()
		ready <- ap
	}
	errc := make(chan error, 1)
	go func() {
		defer cancel()
		st, err := EnsureLogin(ctx, &o)
		b.mu.Lock()
		b.auth = nil
		b.mu.Unlock()
		if err != nil {
			if ctx.Err() == nil || errors.Is(err, ErrAuthExpired) {
				b.setErr(err.Error())
			}
			errc <- err
			return
		}
		st.Disconnected = false
		st.Save(b.o.StatePath)
		b.setErr("")
		b.logf("登录成功：账号 %s", st.User)
		b.poke()
	}()
	select {
	case ap := <-ready:
		return ap, nil
	case err := <-errc:
		return nil, err
	case <-time.After(20 * time.Second):
		cancel()
		return nil, errors.New("连接服务器超时")
	}
}

// ---------- 本地接口 ----------

type ctxKey struct{}

// peerInfo 是本地接口连接对端的信息。
type peerInfo struct {
	unix bool
	uid  int // -1 表示未知
}

func (b *Backend) serve(ctx context.Context, addr string) error {
	ln, err := listenLocal(addr)
	if err != nil {
		return err
	}
	tcp := !strings.HasPrefix(addr, "/")
	host := ln.Addr().String()
	if tcp {
		// TCP 端口任何本机进程都能连：修改类请求要求带上只有本机用户能读到的令牌
		tok := make([]byte, 16)
		rand.Read(tok)
		b.token = hex.EncodeToString(tok)
		path := localTokenPath()
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(b.token), 0o644); err != nil {
			ln.Close()
			return fmt.Errorf("写入本地接口令牌: %w", err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeLocal(w, http.StatusOK, b.Status())
	})
	mux.HandleFunc("POST /up", b.control(func(w http.ResponseWriter, r *http.Request) {
		if err := b.Up(); err != nil {
			writeLocalErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /down", b.control(func(w http.ResponseWriter, r *http.Request) {
		if err := b.Down(); err != nil {
			writeLocalErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /prefs", b.control(func(w http.ResponseWriter, r *http.Request) {
		var p Prefs
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&p); err != nil {
			writeLocal(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
			return
		}
		if err := b.SetPrefs(p); err != nil {
			writeLocal(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeLocal(w, http.StatusOK, b.Status())
	}))
	mux.HandleFunc("POST /update/install", b.control(func(w http.ResponseWriter, r *http.Request) {
		v, err := b.InstallUpdate(r.Context())
		if err != nil {
			writeLocal(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeLocal(w, http.StatusAccepted, map[string]string{"version": v})
	}))
	mux.HandleFunc("POST /logout", b.control(func(w http.ResponseWriter, r *http.Request) {
		if err := b.Logout(r.Context()); err != nil {
			writeLocalErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /login", b.control(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Server string `json:"server"`
		}
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
		ap, err := b.Login(req.Server)
		if err != nil {
			writeLocalErr(w, err)
			return
		}
		writeLocal(w, http.StatusOK, ap)
	}))
	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, r *http.Request) {
		resp, err := b.Messages(r.Context())
		if err != nil {
			writeLocalErr(w, err)
			return
		}
		writeLocal(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /messages/read", b.control(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.MessagesReadRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			writeLocal(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
			return
		}
		resp, err := b.MarkRead(r.Context(), req.IDs)
		if err != nil {
			writeLocalErr(w, err)
			return
		}
		writeLocal(w, http.StatusOK, resp)
	}))
	mux.HandleFunc("GET /links", func(w http.ResponseWriter, r *http.Request) {
		resp, err := b.Links(r.Context())
		if err != nil {
			writeLocalErr(w, err)
			return
		}
		writeLocal(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /ping", b.control(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Peer  string `json:"peer"`
			Count int    `json:"count"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Peer == "" {
			writeLocal(w, http.StatusBadRequest, map[string]string{"error": "请指定要检测的设备"})
			return
		}
		res, err := b.Ping(r.Context(), req.Peer, req.Count)
		if err != nil {
			writeLocalErr(w, err)
			return
		}
		writeLocal(w, http.StatusOK, res)
	}))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 拒绝浏览器发起的请求（跨站请求、DNS 重绑定）
		if r.Header.Get("Origin") != "" || (tcp && r.Host != host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			pi := peerInfo{uid: -1}
			if uc, ok := c.(*net.UnixConn); ok {
				pi.unix = true
				pi.uid = peerUID(uc)
			}
			return context.WithValue(ctx, ctxKey{}, pi)
		},
	}
	go func() {
		<-ctx.Done()
		srv.Close()
		if !tcp {
			os.Remove(addr)
		} else {
			os.Remove(localTokenPath())
		}
	}()
	go srv.Serve(ln)
	return nil
}

// control 检查调用方是否有权控制客户端：Unix 套接字要求 root 或指定的本机用户，TCP 要求令牌。
func (b *Backend) control(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pi, _ := r.Context().Value(ctxKey{}).(peerInfo)
		ok := false
		if pi.unix {
			st, _ := LoadState(b.o.StatePath)
			ok = pi.uid == 0 || pi.uid == os.Getuid() || (st != nil && st.OperatorUID != 0 && pi.uid == st.OperatorUID)
		} else if b.token != "" {
			ok = subtle.ConstantTimeCompare([]byte(r.Header.Get(localTokenHeader)), []byte(b.token)) == 1
		}
		if !ok {
			writeLocal(w, http.StatusForbidden, map[string]string{"error": "没有权限控制 MeshNet：请用 sudo 运行，或安装服务时指定当前用户（meshnet install）"})
			return
		}
		h(w, r)
	}
}

func writeLocal(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeLocalErr(w http.ResponseWriter, err error) {
	writeLocal(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// localTokenPath 是本地接口令牌文件（与状态文件同目录）。
func localTokenPath() string {
	return filepath.Join(filepath.Dir(DefaultStatePath()), "localapi.token")
}

func readLocalToken() string {
	b, err := os.ReadFile(localTokenPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func listenLocal(addr string) (net.Listener, error) {
	if !strings.HasPrefix(addr, "/") {
		return net.Listen("tcp", addr)
	}
	// 已有客户端在运行时不抢占；残留的套接字文件（上次异常退出）直接删除
	if c, err := net.DialTimeout("unix", addr, time.Second); err == nil {
		c.Close()
		return nil, errors.New("已有 MeshNet 客户端在运行（" + addr + "）")
	}
	os.Remove(addr)
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	os.Chmod(addr, 0o666) // 所有本机用户都能查询状态；修改类请求另做权限检查
	return ln, nil
}
