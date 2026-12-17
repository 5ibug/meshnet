// meshnet 是 MeshNet 客户端。
//
//	meshnet up --server https://mesh.example.com   首次登录（在浏览器中批准）并连接
//	meshnet up                                     之后直接连接
//	meshnet login / install / uninstall            登录、安装或移除系统服务（开机自启）
//	meshnet status                                 查看设备列表与连接方式
//	meshnet logout                                 注销本设备
//	meshnet version                                显示版本
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/tui"
	"github.com/5ibug/meshnet/internal/update"
)

// version 由 build.sh 通过 -ldflags "-X main.version=..." 写入。
var version = "dev"

func usage() {
	fmt.Fprint(os.Stderr, `MeshNet 客户端（需要管理员 / root 权限）

用法:
  meshnet up [--server URL] [--name 设备名] [--no-browser] [-v]
        登录（首次）并连接到虚拟网络，前台运行，Ctrl+C 断开。
        首次登录会给出一个网址，在浏览器中登录账号并批准本设备即可；
        还没有账号请先在 <服务器地址>/user/ 注册。不指定 --server 时使用 `+client.DefaultServer+`
  meshnet up --server URL --user 用户名 [--password 密码]
        用已有账号的密码直接登录（适合没有浏览器的服务器）
  meshnet login [--server URL] [--user 用户名]
        只登录、不连接（配合系统服务使用）
  meshnet install
        安装为系统服务，开机自动连接（macOS launchd / Linux systemd / Windows 服务）
  meshnet uninstall
        移除系统服务
  meshnet tui
        终端界面：查看设备与连接方式，登录、连接、断开（不需要管理员权限）
  meshnet status [--json]
        查看同账号下的所有设备，以及到每台设备是直连还是经中继
  meshnet doctor [--json]
        网络诊断：逐项检查后台服务、登录、服务器、中继、MagicDNS、直连条件，给出处理建议。
        输出不含令牌、密钥和公网 IP，可以直接发给管理员
  meshnet ping [设备] [-c 次数]
        延迟检测：实时测量本机到某台设备的延迟与连接方式；不指定设备时检测所有在线设备，
        并列出其他设备之间的连接情况
  meshnet messages [--read]
        消息中心：查看服务器发布的公告，--read 标记全部已读
  meshnet feedback
        问题反馈：打开 `+protocol.FeedbackURL+`
  meshnet set [--advertise-routes 网段,...] [--accept-routes=true|false]
        子网路由：让本机为其他设备转发所在局域网（如 192.168.1.0/24），
        申请后需要在 <服务器地址>/user/ 批准；--advertise-routes= 留空表示不再转发。
        --accept-routes=false 表示本机不使用其他设备转发的网段
  meshnet down
        断开连接（后台服务不再自动连接，直到 meshnet up）
  meshnet logout
        注销本设备（从网络中移除）
  meshnet update
        下载并安装最新版本（后台服务会自动重新启动）
  meshnet set --auto-update=true|false
        发现新版本后自动安装（需要安装为系统服务）
  meshnet version
        显示版本

所有命令都支持 --state 指定状态文件路径，默认 `+client.DefaultStatePath()+`
`)
}

func main() {
	log.SetFlags(log.Ltime)
	if runningAsService() {
		return // Windows 服务管理器启动时，在 runningAsService 中运行完毕
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "up":
		err = cmdUp(ctx, os.Args[2:])
	case "login":
		err = cmdLogin(ctx, os.Args[2:])
	case "install":
		err = cmdInstall(os.Args[2:])
	case "uninstall":
		err = cmdUninstall(os.Args[2:])
	case "status":
		err = cmdStatus(ctx, os.Args[2:])
	case "doctor":
		err = cmdDoctor(ctx, os.Args[2:])
	case "tui":
		err = tui.Run(tui.Options{Local: &client.LocalClient{}, OpenBrowser: openBrowser, Version: version})
	case "ping":
		err = cmdPing(ctx, os.Args[2:])
	case "messages":
		err = cmdMessages(ctx, os.Args[2:])
	case "feedback":
		err = cmdFeedback()
	case "down":
		err = cmdDown(ctx, os.Args[2:])
	case "set":
		err = cmdSet(ctx, os.Args[2:])
	case "logout":
		err = cmdLogout(ctx, os.Args[2:])
	case "update":
		err = cmdUpdate(ctx, os.Args[2:])
	case "restart-service":
		err = cmdRestartService(os.Args[2:]) // 内部使用：Windows 服务自动更新后由它重新启动服务
	case "version", "--version", "-version":
		if len(os.Args) > 2 && os.Args[2] == "--short" {
			fmt.Println(version) // 自动安装时用来确认新程序能运行
			return
		}
		runVersion()
	case "-h", "--help", "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

// loginFlags 注册 up / login 共用的登录参数。
func loginFlags(fs *flag.FlagSet, o *client.Options) (noBrowser *bool) {
	fs.StringVar(&o.StatePath, "state", client.DefaultStatePath(), "状态文件路径")
	fs.StringVar(&o.ServerURL, "server", "", "服务器地址（默认 "+client.DefaultServer+"）")
	fs.StringVar(&o.User, "user", "", "用密码登录时的账号用户名（不提供则在浏览器中批准登录）")
	fs.StringVar(&o.Password, "password", os.Getenv("MESHNET_PASSWORD"), "账号密码（也可用环境变量 MESHNET_PASSWORD）")
	fs.StringVar(&o.Hostname, "name", "", "设备名（默认使用主机名）")
	return fs.Bool("no-browser", false, "浏览器授权登录时不自动打开浏览器")
}

func interactiveLogin(o *client.Options, noBrowser bool) {
	o.PromptPassword = func() (string, error) {
		return readPassword("密码: ")
	}
	o.ShowAuth = func(url, code string) { showAuth(url, code, noBrowser) }
}

func showAuth(url, code string, noBrowser bool) {
	fmt.Fprintf(os.Stderr, "\n请在浏览器中打开下面的网址，登录账号后批准本设备：\n\n    %s\n\n授权码：%s（请核对网页上显示的授权码一致）\n还没有账号可以在同一网页上注册。等待批准中…\n\n", url, code)
	if !noBrowser {
		openBrowser(url)
	}
}

// recordOperator 记录允许控制客户端的本机普通用户（经 sudo 运行时为原用户），uid 为 0 时自动判断。
func recordOperator(st *client.State, uid int) {
	if uid == 0 {
		if v, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil {
			uid = v
		}
	}
	if uid > 0 {
		st.OperatorUID = uid
	}
}

func cmdUp(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	o := client.Options{}
	noBrowser := loginFlags(fs, &o)
	fs.IntVar(&o.MTU, "mtu", client.DefaultMTU, "虚拟网卡 MTU")
	fs.BoolVar(&o.Verbose, "v", false, "输出 WireGuard 详细日志")
	fs.BoolVar(&o.DisableMagicDNS, "no-dns", false, "不修改系统 DNS（不能用 设备名.mesh 访问）")
	service := fs.Bool("service", false, "以系统服务方式运行（由 meshnet install 设置，不交互）")
	var advertise *string
	fs.Func("advertise-routes", "为其他设备转发的局域网网段，逗号分隔（同 meshnet set --advertise-routes）", func(v string) error {
		advertise = &v
		return nil
	})
	fs.Parse(args)
	o.Version = version
	o.LocalAPI = client.DefaultLocalAPI()
	if *service {
		if !isAdmin() {
			return fmt.Errorf("%s", adminHint)
		}
		log.Printf("MeshNet 客户端 %s（后台服务）", version)
		return runService(ctx, o)
	}

	// 后台服务（或另一个前台客户端）在运行：通过本地接口让它连接
	lc := &client.LocalClient{}
	if st, err := lc.Status(ctx); err == nil {
		if o.User != "" {
			if err := passwordLoginForDaemon(ctx, &o); err != nil {
				return err
			}
		} else if st.State == "needs_login" || (o.ServerURL != "" && strings.TrimRight(o.ServerURL, "/") != st.Server) {
			if err := daemonLogin(ctx, lc, o.ServerURL, *noBrowser); err != nil {
				return err
			}
		}
		if advertise != nil {
			if err := setPrefs(ctx, o.StatePath, advertise, nil, nil); err != nil {
				return err
			}
		}
		if err := lc.Up(ctx); err != nil {
			return err
		}
		return waitRunning(ctx, lc)
	}
	if serviceInstalled() {
		return errors.New("已安装系统服务但没有在运行，请检查服务状态（macOS: /var/log/meshnet.log，Linux: journalctl -u meshnet，Windows: 服务 MeshNet）")
	}

	// 前台运行
	if !isAdmin() {
		return fmt.Errorf("%s", adminHint)
	}
	log.Printf("MeshNet 客户端 %s", version)
	interactiveLogin(&o, *noBrowser)
	st, err := client.EnsureLogin(ctx, &o)
	if err != nil {
		return err
	}
	st.Disconnected = false
	recordOperator(st, 0)
	if advertise != nil {
		routes, err := protocol.ParseRoutes(*advertise, netip.Prefix{})
		if err != nil {
			return err
		}
		st.AdvertiseRoutes = routes
	}
	if err := st.Save(o.StatePath); err != nil {
		return err
	}
	if len(st.AdvertiseRoutes) > 0 {
		log.Printf("子网路由：申请转发 %s，请在 %s/user/ 批准", protocol.FormatRoutes(st.AdvertiseRoutes), st.Server)
	}
	return client.NewBackend(o).Run(ctx)
}

// passwordLoginForDaemon 用密码登录（写入状态文件），之后由后台服务连接。
func passwordLoginForDaemon(ctx context.Context, o *client.Options) error {
	if !isAdmin() {
		return fmt.Errorf("用密码登录需要写入状态文件，%s", adminHint)
	}
	interactiveLogin(o, true)
	st, err := client.LoadState(o.StatePath)
	if err != nil {
		return err
	}
	if st.Token != "" && o.User != st.User {
		return errors.New("本设备已登录账号 " + st.User + "，要换账号请先 meshnet logout")
	}
	_, err = client.EnsureLogin(ctx, o)
	return err
}

// daemonLogin 让后台服务发起浏览器授权，并等待用户批准。
func daemonLogin(ctx context.Context, lc *client.LocalClient, server string, noBrowser bool) error {
	ap, err := lc.Login(ctx, server)
	if err != nil {
		return err
	}
	showAuth(ap.URL, ap.Code, noBrowser)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		st, err := lc.Status(ctx)
		if err != nil {
			return err
		}
		if st.State != "logging_in" {
			if st.State == "needs_login" {
				if st.Error != "" {
					return errors.New(st.Error)
				}
				return errors.New("登录没有完成")
			}
			fmt.Printf("登录成功：账号 %s\n", st.User)
			return nil
		}
	}
}

// waitRunning 等待后台服务连接成功并打印状态。
func waitRunning(ctx context.Context, lc *client.LocalClient) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, err := lc.Status(ctx)
		if err != nil {
			return err
		}
		if st.State == "running" {
			printStatus(st)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	st, _ := lc.Status(ctx)
	if st != nil && st.Error != "" {
		return errors.New("连接失败: " + st.Error)
	}
	return errors.New("后台服务 30 秒内没有连上，稍后用 meshnet status 查看")
}

// cmdSet 修改子网路由设置：客户端在运行时经本地接口立即生效，否则直接修改状态文件。
func cmdSet(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("set", flag.ExitOnError)
	statePath := fs.String("state", client.DefaultStatePath(), "状态文件路径")
	var advertise *string
	var accept, autoUpdate *bool
	boolFlag := func(dst **bool) func(string) error {
		return func(v string) error {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return errors.New("应为 true 或 false")
			}
			*dst = &b
			return nil
		}
	}
	fs.Func("advertise-routes", "为其他设备转发的局域网网段，逗号分隔，如 192.168.1.0/24；留空表示不再转发", func(v string) error {
		advertise = &v
		return nil
	})
	fs.Func("accept-routes", "是否使用其他设备转发的网段（true / false，默认 true）", boolFlag(&accept))
	fs.Func("auto-update", "发现新版本后是否自动安装（true / false，默认 false，需要安装为系统服务）", boolFlag(&autoUpdate))
	fs.Parse(args)
	if advertise == nil && accept == nil && autoUpdate == nil {
		fs.Usage()
		return errors.New("没有要修改的设置")
	}
	return setPrefs(ctx, *statePath, advertise, accept, autoUpdate)
}

func setPrefs(ctx context.Context, statePath string, advertise *string, accept, autoUpdate *bool) error {
	var p client.Prefs
	if advertise != nil {
		routes, err := protocol.ParseRoutes(*advertise, netip.Prefix{})
		if err != nil {
			return err
		}
		p.AdvertiseRoutes = &routes
	}
	p.AcceptRoutes = accept
	p.AutoUpdate = autoUpdate

	var server string
	var routes, approved []netip.Prefix
	st, err := (&client.LocalClient{}).SetPrefs(ctx, p)
	switch {
	case err == nil:
		server, routes, approved = st.Server, st.AdvertiseRoutes, st.Self.Routes
	case errors.Is(err, client.ErrNotRunning):
		// 客户端没有运行：直接修改状态文件，下次连接时生效
		if !isAdmin() {
			return fmt.Errorf("客户端没有运行，需要直接修改状态文件，%s", adminHint)
		}
		s, err := client.LoadState(statePath)
		if err != nil {
			return err
		}
		if p.AdvertiseRoutes != nil {
			s.AdvertiseRoutes = *p.AdvertiseRoutes
		}
		if accept != nil {
			s.NoAcceptRoutes = !*accept
		}
		if autoUpdate != nil {
			s.AutoUpdate = *autoUpdate
		}
		if err := s.Save(statePath); err != nil {
			return err
		}
		server, routes = s.Server, s.AdvertiseRoutes
		fmt.Println("客户端没有运行，设置已保存，下次连接时生效。")
	default:
		return err
	}
	if autoUpdate != nil {
		if *autoUpdate {
			fmt.Println("已开启自动更新：后台服务发现新版本后会自动下载安装并重新启动。")
		} else {
			fmt.Println("已关闭自动更新。可以用 meshnet update 手动更新。")
		}
	}
	if accept != nil {
		if *accept {
			fmt.Println("本机会使用其他设备转发的网段。")
		} else {
			fmt.Println("本机不再使用其他设备转发的网段。")
		}
	}
	if advertise != nil {
		if len(routes) == 0 {
			fmt.Println("本机不再为其他设备转发局域网。")
			return nil
		}
		var pending []netip.Prefix
		for _, r := range routes {
			if !slices.Contains(approved, r) {
				pending = append(pending, r)
			}
		}
		fmt.Printf("已申请转发 %s。\n", protocol.FormatRoutes(routes))
		if len(pending) > 0 {
			if server == "" {
				server = client.DefaultServer
			}
			fmt.Printf("还需要在 %s/user/ 的设备列表中批准 %s 后才会生效。\n", server, protocol.FormatRoutes(pending))
		}
	}
	return nil
}

func cmdDown(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("down", flag.ExitOnError)
	fs.Parse(args)
	if err := (&client.LocalClient{}).Down(ctx); err != nil {
		if errors.Is(err, client.ErrNotRunning) {
			return errors.New("客户端没有在运行")
		}
		return err
	}
	fmt.Println("已断开。用 meshnet up 重新连接。")
	return nil
}

func cmdLogin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	o := client.Options{}
	noBrowser := loginFlags(fs, &o)
	fs.Parse(args)

	lc := &client.LocalClient{}
	if _, err := lc.Status(ctx); err == nil {
		if o.User != "" {
			if err := passwordLoginForDaemon(ctx, &o); err != nil {
				return err
			}
			fmt.Println("登录成功")
			return lc.Up(ctx)
		}
		return daemonLogin(ctx, lc, o.ServerURL, *noBrowser)
	}

	if !isAdmin() {
		return fmt.Errorf("%s", adminHint)
	}
	interactiveLogin(&o, *noBrowser)
	st, err := client.LoadState(o.StatePath)
	if err == nil && st.Token != "" && (o.ServerURL == "" || strings.TrimRight(o.ServerURL, "/") == st.Server) && (o.User == "" || o.User == st.User) {
		fmt.Printf("已经登录：账号 %s，服务器 %s。要换账号请先 meshnet logout\n", st.User, st.Server)
		return nil
	}
	st, err = client.EnsureLogin(ctx, &o)
	if err != nil {
		return err
	}
	fmt.Printf("登录成功：账号 %s，服务器 %s\n", st.User, st.Server)
	if serviceInstalled() {
		fmt.Println("后台服务会在几秒内自动连接。")
	} else {
		fmt.Println("现在可以运行 meshnet up 连接，或 meshnet install 安装为开机自启的系统服务。")
	}
	return nil
}

// runService 是系统服务的主循环：未登录时等待登录，连接中断后自动重试，并提供本地接口。
// 安装了新版本后退出进程（退出码非 0），由服务管理器用新程序重新启动
// （systemd Restart=always、launchd KeepAlive）。Windows 上返回 ErrRestart，由 winService 处理。
func runService(ctx context.Context, o client.Options) error {
	o.Service = true
	err := client.NewBackend(o).Run(ctx)
	if errors.Is(err, client.ErrRestart) && runtime.GOOS != "windows" {
		log.Printf("已安装新版本，退出后由服务管理器重新启动")
		os.Exit(75)
	}
	return err
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	statePath := fs.String("state", client.DefaultStatePath(), "状态文件路径")
	operator := fs.Int("operator", 0, "允许控制客户端的本机用户 ID（默认为运行 sudo 的用户；GUI / TUI 以该用户运行）")
	fs.Parse(args)
	if !isAdmin() {
		return fmt.Errorf("%s", adminHint)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if st, err := client.LoadState(*statePath); err == nil {
		recordOperator(st, *operator)
		if err := st.Save(*statePath); err != nil {
			return err
		}
	}
	if err := installService(exe); err != nil {
		return fmt.Errorf("安装系统服务失败: %w", err)
	}
	fmt.Println("已安装为系统服务，开机自动连接。")
	if st, err := client.LoadState(*statePath); err != nil || st.Token == "" {
		fmt.Println("本设备还没有登录，请运行：meshnet login")
	}
	fmt.Println("查看状态：meshnet status    移除服务：meshnet uninstall")
	return nil
}

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	fs.Parse(args)
	if !isAdmin() {
		return fmt.Errorf("%s", adminHint)
	}
	if err := uninstallService(); err != nil {
		return fmt.Errorf("移除系统服务失败: %w", err)
	}
	fmt.Println("已移除系统服务（登录状态保留，可以继续用 meshnet up 前台运行）。")
	return nil
}

// cmdDoctor 运行网络诊断；有检查失败时退出码为 1，便于脚本判断。
func cmdDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	fs.Parse(args)
	r := client.Diagnose(ctx, nil, nil)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	} else {
		fmt.Println(r.Text())
	}
	if r.Failed() {
		os.Exit(1)
	}
	return nil
}

func cmdStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	statePath := fs.String("state", client.DefaultStatePath(), "状态文件路径")
	asJSON := fs.Bool("json", false, "以 JSON 输出（客户端运行时）")
	fs.Parse(args)

	// 客户端正在运行：从本地接口取实时状态（含直连/中继）
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stat, err := client.GetStatus(ctx, "")
	if err == nil {
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(stat)
		}
		printStatus(stat)
		if stat.Unread > 0 {
			fmt.Printf("\n消息中心：%d 条未读（meshnet messages 查看）\n", stat.Unread)
		}
		return nil
	}
	if !errors.Is(err, client.ErrNotRunning) {
		return fmt.Errorf("查询本机客户端状态失败: %w", err)
	}
	if *asJSON {
		return err
	}

	// 未运行：向服务器查询设备列表
	st, err := loggedInState(*statePath)
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("本机客户端未运行；要查看账号下的设备列表，%s", adminHint)
	}
	if err != nil {
		return err
	}
	nm, err := client.FetchNetMap(ctx, st.Server, st.Token, 0)
	if err != nil {
		return err
	}
	fmt.Printf("本机客户端未运行。账号: %s  服务器: %s\n", st.User, st.Server)
	fmt.Println(client.FormatNetMap(nm, nil))
	return nil
}

func printStatus(s *client.Status) {
	defer func() {
		switch {
		case s.Installing != "":
			fmt.Printf("\n正在安装新版本 %s，完成后后台服务自动重新启动\n", s.Installing)
		default:
			printUpdate(s.Update)
			if s.InstallError != "" {
				fmt.Println("上次安装更新失败：" + s.InstallError)
			}
		}
	}()
	switch s.State {
	case "needs_login":
		fmt.Printf("未登录（服务器 %s）。运行 meshnet login 登录\n", s.Server)
		return
	case "logging_in":
		fmt.Printf("等待在浏览器中批准登录：%s（授权码 %s）\n", s.AuthURL, s.AuthCode)
		return
	case "stopped":
		fmt.Printf("已断开（账号 %s）。运行 meshnet up 连接\n", s.User)
		return
	case "starting":
		msg := "正在连接…"
		if s.Error != "" {
			msg = "连接失败，稍后自动重试：" + s.Error
		}
		fmt.Printf("%s（账号 %s，服务器 %s）\n", msg, s.User, s.Server)
		return
	}
	fmt.Printf("本机   %s  %v  %s（账号 %s，服务器 %s）\n", s.Self.Name, s.Self.IP, s.DNSName, s.User, s.Server)
	fmt.Printf("中继   %s\n", s.RelaySummary())
	if s.ListenPort != 0 {
		pm := ""
		if s.PortMap != "" {
			pm = "，端口映射 " + s.PortMap
		}
		v6 := "不可用"
		if s.IPv6 {
			v6 = "可用"
		}
		fmt.Printf("P2P    UDP %d，NAT：%s，IPv6：%s%s\n", s.ListenPort, natName(s.NAT), v6, pm)
	}
	if len(s.AdvertiseRoutes) > 0 {
		var on, pending []netip.Prefix
		for _, r := range s.AdvertiseRoutes {
			if slices.Contains(s.Self.Routes, r) {
				on = append(on, r)
			} else {
				pending = append(pending, r)
			}
		}
		line := "转发   "
		if len(on) > 0 {
			line += "为其他设备转发 " + protocol.FormatRoutes(on)
		}
		if len(pending) > 0 {
			if len(on) > 0 {
				line += "；"
			}
			line += protocol.FormatRoutes(pending) + " 等待在 " + s.Server + "/user/ 批准"
		}
		fmt.Println(line)
	}
	if !s.AcceptRoutes {
		fmt.Println("路由   不使用其他设备转发的网段（meshnet set --accept-routes=true 开启）")
	}
	if len(s.Peers) == 0 {
		fmt.Println("\n同账号下还没有其他设备。")
		return
	}
	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "设备\t虚拟 IP\t域名\t系统\t连接\t收 / 发")
	for _, p := range s.Peers {
		var conn string
		switch p.Path {
		case "direct":
			name := "直连"
			if p.LAN {
				name = "局域网直连"
			}
			conn = fmt.Sprintf("%s %s  %.1f ms", name, p.Addr, p.LatencyMs)
			if p.Idle {
				conn = fmt.Sprintf("空闲（上次%s %s）", name, p.Addr)
			}
			if p.LossPct >= 1 {
				conn += fmt.Sprintf("  丢包 %.0f%%", p.LossPct)
			}
		case "relay":
			conn = "中继"
			if p.Idle {
				conn = "空闲"
			} else if p.Addr != "" {
				conn = fmt.Sprintf("中继（直连 %s 丢包 %.0f%%）", p.Addr, p.LossPct)
			}
		default:
			conn = "离线"
			if !p.LastSeen.IsZero() {
				conn += "，最后在线 " + p.LastSeen.Local().Format("01-02 15:04")
			}
		}
		traffic := "-"
		if p.RxBytes+p.TxBytes > 0 {
			traffic = fmtBytes(p.RxBytes) + " / " + fmtBytes(p.TxBytes)
		}
		fmt.Fprintf(tw, "%s\t%v\t%s\t%s\t%s\t%s\n", p.Name, p.IP, p.DNSName, osName(p.OS), conn, traffic)
	}
	tw.Flush()
	for _, p := range s.Peers {
		for _, r := range p.Routes {
			if r.Active {
				fmt.Printf("经 %s 访问局域网 %v\n", p.Name, r.Prefix)
			} else {
				fmt.Printf("%s 转发 %v（未使用：%s）\n", p.Name, r.Prefix, r.Note)
			}
		}
	}
}

func natName(s string) string {
	switch s {
	case "none":
		return "无（公网 IP）"
	case "easy":
		return "锥型，易打洞"
	case "hard":
		return "对称型，难打洞"
	}
	return "探测中"
}

func osName(s string) string {
	switch s {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "ios":
		return "iOS"
	case "android":
		return "Android"
	case "fnos":
		return "飞牛 fnOS"
	}
	return s
}

func fmtBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n), 0
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

func cmdLogout(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	statePath := fs.String("state", client.DefaultStatePath(), "状态文件路径")
	fs.Parse(args)
	lc := &client.LocalClient{}
	if _, err := lc.Status(ctx); err == nil {
		if err := lc.Logout(ctx); err != nil {
			return err
		}
		fmt.Println("已注销本设备")
		return nil
	}
	if !isAdmin() {
		return fmt.Errorf("%s", adminHint)
	}
	st, err := loggedInState(*statePath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.Logout(ctx, st.Server, st.Token); err != nil && err != client.ErrUnauthorized {
		return err
	}
	st.Token = ""
	if err := st.Save(*statePath); err != nil {
		return err
	}
	fmt.Println("已注销本设备")
	return nil
}

func loggedInState(path string) (*client.State, error) {
	st, err := client.LoadState(path)
	if err != nil {
		return nil, err
	}
	if st.Token == "" {
		return nil, fmt.Errorf("尚未登录，请先运行 meshnet up 或 meshnet login")
	}
	return st, nil
}

// readPassword 读取密码。在终端中输入时不回显；标准输入不是终端（如管道）时按行读取。
func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	// 优先直接读控制台：即使标准输入被重定向也不会回显
	if f, err := openConsole(); err == nil {
		defer f.Close()
		if fd := int(f.Fd()); term.IsTerminal(fd) {
			b, err := term.ReadPassword(fd)
			fmt.Fprintln(os.Stderr)
			return strings.TrimSpace(string(b)), err
		}
	}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line), err
}

// printUpdate 在有新版本时提示下载地址。
func printUpdate(u *update.Info) {
	if u == nil {
		return
	}
	link := u.URL
	if link == "" {
		link = u.PageURL
	}
	fmt.Printf("\n有新版本 %s：%s\n", u.Version, link)
	if update.Installable(u) {
		fmt.Println("运行 meshnet update 安装（meshnet set --auto-update=true 开启自动更新）")
	}
}

// runVersion 打印版本号，并向服务器查询是否有新版本。
func runVersion() {
	fmt.Println("meshnet", version)
	if !update.Valid(version) {
		return
	}
	server := client.DefaultServer
	if st, err := client.LoadState(client.DefaultStatePath()); err == nil && st.Server != "" {
		server = st.Server
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := update.Check(ctx, server, version)
	switch {
	case err != nil:
		fmt.Println("检查更新失败:", err)
	case info == nil:
		fmt.Println("已是最新版本")
	default:
		printUpdate(info)
	}
}
