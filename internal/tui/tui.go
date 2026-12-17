// Package tui 是 MeshNet 的终端界面（meshnet tui），通过本地接口查看与控制后台客户端。
package tui

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/update"
)

// Options 是终端界面的参数。
type Options struct {
	Local       *client.LocalClient
	OpenBrowser func(url string)
	Version     string
}

// Run 启动全屏终端界面，直到用户退出。
func Run(o Options) error {
	if o.Local == nil {
		o.Local = &client.LocalClient{}
	}
	_, err := tea.NewProgram(&model{o: o}, tea.WithAltScreen()).Run()
	return err
}

// ---------- 样式 ----------

var (
	colInk    = lipgloss.AdaptiveColor{Light: "#1D2A33", Dark: "#E6EDF1"}
	colMuted  = lipgloss.AdaptiveColor{Light: "#5F6F7A", Dark: "#8FA0AB"}
	colDirect = lipgloss.AdaptiveColor{Light: "#1F7A5C", Dark: "#4CC38A"}
	colRelay  = lipgloss.AdaptiveColor{Light: "#B7791F", Dark: "#E3A33B"}
	colDanger = lipgloss.AdaptiveColor{Light: "#B3261E", Dark: "#F2766B"}

	sTitle  = lipgloss.NewStyle().Bold(true).Foreground(colInk)
	sMuted  = lipgloss.NewStyle().Foreground(colMuted)
	sDirect = lipgloss.NewStyle().Foreground(colDirect)
	sRelay  = lipgloss.NewStyle().Foreground(colRelay)
	sDanger = lipgloss.NewStyle().Foreground(colDanger)
	sBold   = lipgloss.NewStyle().Bold(true)
	sSel    = lipgloss.NewStyle().Reverse(true)
	sKey    = lipgloss.NewStyle().Bold(true).Foreground(colInk)
	sBox    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colMuted).Padding(0, 2)
)

// ---------- 模型 ----------

type statusMsg struct {
	st  *client.Status
	err error
}

type actionMsg struct {
	text string
	err  error
}

type loginMsg struct {
	ap  *client.AuthPrompt
	err error
}

type tickMsg struct{}

type model struct {
	o      Options
	st     *client.Status
	err    error
	cursor int
	width  int
	height int

	notice    string
	noticeErr bool
	noticeAt  time.Time
	confirm   string // 等待确认的操作（"logout"）
	busy      bool
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.fetch(), tick()) }

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) fetch() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := m.o.Local.Status(ctx)
		return statusMsg{st, err}
	}
}

func (m *model) act(okText string, f func(context.Context) error) tea.Cmd {
	m.busy = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return actionMsg{okText, f(ctx)}
	}
}

func (m *model) say(text string, isErr bool) {
	m.notice, m.noticeErr, m.noticeAt = text, isErr, time.Now()
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tickMsg:
		return m, tea.Batch(m.fetch(), tick())
	case statusMsg:
		m.st, m.err = msg.st, msg.err
		if m.st != nil && m.cursor >= len(m.st.Peers) {
			m.cursor = max(0, len(m.st.Peers)-1)
		}
	case actionMsg:
		m.busy = false
		if msg.err != nil {
			m.say(msg.err.Error(), true)
		} else if msg.text != "" {
			m.say(msg.text, false)
		}
		return m, m.fetch()
	case loginMsg:
		m.busy = false
		if msg.err != nil {
			m.say(msg.err.Error(), true)
		} else if m.o.OpenBrowser != nil {
			m.o.OpenBrowser(msg.ap.URL)
			m.say("已在浏览器中打开登录页面", false)
		}
		return m, m.fetch()
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyMsg) tea.Cmd {
	if m.confirm != "" {
		c := m.confirm
		m.confirm = ""
		if k.String() == "y" || k.String() == "Y" {
			if c == "logout" {
				return m.act("已注销本设备", m.o.Local.Logout)
			}
		}
		m.say("已取消", false)
		return nil
	}
	switch k.String() {
	case "q", "ctrl+c", "esc":
		return tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.st != nil && m.cursor < len(m.st.Peers)-1 {
			m.cursor++
		}
	case "r":
		return m.fetch()
	}
	if m.st == nil || m.busy {
		return nil
	}
	switch k.String() {
	case "u":
		return m.act("正在连接…", m.o.Local.Up)
	case "d":
		return m.act("已断开", m.o.Local.Down)
	case "l":
		if m.st.State == "logging_in" && m.o.OpenBrowser != nil {
			m.o.OpenBrowser(m.st.AuthURL)
			return nil
		}
		m.busy = true
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ap, err := m.o.Local.Login(ctx, "")
			return loginMsg{ap, err}
		}
	case "o":
		if m.st.State != "needs_login" {
			m.confirm = "logout"
		}
	case "c":
		if p := m.selected(); p != nil {
			text := p.IP.String()
			if err := copyText(text); err != nil {
				m.say("复制失败: "+err.Error(), true)
			} else {
				m.say("已复制 "+text, false)
			}
		}
	case "n":
		if p := m.selected(); p != nil && p.DNSName != "" {
			if err := copyText(p.DNSName); err != nil {
				m.say("复制失败: "+err.Error(), true)
			} else {
				m.say("已复制 "+p.DNSName, false)
			}
		}
	case "v":
		if u := m.st.Update; u != nil && m.st.CanInstall && update.Installable(u) {
			if m.st.Installing != "" {
				return nil
			}
			return m.act("正在下载并安装 "+u.Version+"，完成后后台服务自动重新启动", func(ctx context.Context) error {
				_, err := m.o.Local.InstallUpdate(ctx)
				return err
			})
		}
		if u := m.st.Update; u != nil && m.o.OpenBrowser != nil {
			link := u.URL
			if link == "" {
				link = u.PageURL
			}
			m.o.OpenBrowser(link)
			m.say("已在浏览器中下载新版本 "+u.Version, false)
		}
	case "p":
		if p := m.selected(); p != nil && m.st.State == "running" {
			if !p.Online {
				m.say(p.Name+" 不在线", true)
				return nil
			}
			m.say("正在检测到 "+p.Name+" 的延迟…", false)
			m.busy = true
			ip := p.IP.String()
			return func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				r, err := m.o.Local.Ping(ctx, ip, 5)
				if err != nil {
					return actionMsg{err: err}
				}
				return actionMsg{text: pingText(r)}
			}
		}
	case "m":
		if len(m.st.Popups) > 0 {
			var ids []int64
			for _, msg := range m.st.Popups {
				ids = append(ids, msg.ID)
			}
			return m.act("公告已标记为已读", func(ctx context.Context) error {
				_, err := m.o.Local.MarkRead(ctx, ids)
				return err
			})
		}
	case "f":
		if m.o.OpenBrowser != nil {
			m.o.OpenBrowser(protocol.FeedbackURL)
			m.say("已在浏览器中打开问题反馈页面", false)
		}
	case "w":
		if m.o.OpenBrowser != nil {
			m.o.OpenBrowser(strings.TrimRight(m.st.Server, "/") + "/user/")
			m.say("已在浏览器中打开用户面板", false)
		}
	}
	return nil
}

// pingText 是延迟检测结果的一行描述。
func pingText(r *client.PingResult) string {
	path := map[string]string{"direct": "直连", "relay": "中继", "offline": "离线"}[r.Path]
	if r.Path == "direct" && r.LAN {
		path = "局域网直连"
	}
	if r.Path == "relay" && r.Relay != "" {
		path = "中继（" + r.Relay + "）"
	}
	switch {
	case r.Error != "":
		return r.Peer + "：" + r.Error
	case r.Recv == 0:
		return fmt.Sprintf("%s：超时，%d 个探测包全部丢失（%s）", r.Peer, r.Sent, path)
	}
	return fmt.Sprintf("%s：平均 %.1fms（最小 %.1f / 最大 %.1f），丢包 %.0f%%，%s", r.Peer, r.AvgMs, r.MinMs, r.MaxMs, r.LossPct, path)
}

func (m *model) selected() *client.PeerInfo {
	if m.st == nil || m.cursor < 0 || m.cursor >= len(m.st.Peers) {
		return nil
	}
	return &m.st.Peers[m.cursor]
}

// ---------- 渲染 ----------

func (m *model) View() string {
	var b strings.Builder
	b.WriteString(m.header())
	if m.err == nil && m.st != nil && m.st.Update != nil {
		u := m.st.Update
		line := fmt.Sprintf("有新版本 %s（当前 %s），按 v 下载", u.Version, m.st.Version)
		switch {
		case m.st.Installing != "":
			line = fmt.Sprintf("正在安装新版本 %s，完成后后台服务自动重新启动…", m.st.Installing)
		case m.st.CanInstall && update.Installable(u):
			line = fmt.Sprintf("有新版本 %s（当前 %s），按 v 安装", u.Version, m.st.Version)
			if m.st.InstallError != "" {
				line += "（上次安装失败：" + m.st.InstallError + "）"
			}
		}
		if u.Force {
			line = "重要更新：" + line
		}
		b.WriteString("\n" + sRelay.Render(line))
	}
	if m.err == nil && m.st != nil {
		for _, msg := range m.st.Popups {
			b.WriteString("\n" + sRelay.Render("公告："+msg.Title) + "  " + sMuted.Render(strings.ReplaceAll(strings.TrimSpace(msg.Body), "\n", " ")))
		}
		if len(m.st.Popups) > 0 {
			b.WriteString("\n" + sMuted.Render("按 m 标记为已读"))
		} else if m.st.Unread > 0 {
			b.WriteString("\n" + sMuted.Render(fmt.Sprintf("消息中心：%d 条未读（meshnet messages 查看）", m.st.Unread)))
		}
	}
	b.WriteString("\n\n")
	b.WriteString(m.body())
	b.WriteString("\n")
	if m.notice != "" && time.Since(m.noticeAt) < 6*time.Second {
		st := sMuted
		if m.noticeErr {
			st = sDanger
		}
		b.WriteString(st.Render(m.notice) + "\n")
	} else {
		b.WriteString("\n")
	}
	b.WriteString(m.footer())
	return lipgloss.NewStyle().Padding(1, 2).Render(b.String())
}

func stateLabel(st *client.Status) string {
	switch st.State {
	case "running":
		return sDirect.Render("● 已连接")
	case "starting":
		if st.Error != "" {
			return sDanger.Render("● 连接失败，自动重试中")
		}
		return sRelay.Render("● 正在连接")
	case "stopped":
		return sMuted.Render("○ 已断开")
	case "logging_in":
		return sRelay.Render("● 等待浏览器批准")
	case "needs_login":
		return sMuted.Render("○ 未登录")
	}
	return st.State
}

func (m *model) header() string {
	title := sTitle.Render("MeshNet")
	if m.st == nil && m.err == nil {
		return title + "  " + sMuted.Render("…")
	}
	if m.err != nil {
		if errors.Is(m.err, client.ErrNotRunning) {
			return title + "  " + sDanger.Render("○ 客户端未运行")
		}
		return title + "  " + sDanger.Render("○ 无法读取状态")
	}
	st := m.st
	line := title + "  " + stateLabel(st)
	if st.User != "" {
		line += sMuted.Render(fmt.Sprintf("    %s @ %s", st.User, strings.TrimPrefix(strings.TrimPrefix(st.Server, "https://"), "http://")))
	}
	if st.State != "running" {
		return line
	}
	self := fmt.Sprintf("本机  %s  %v", sBold.Render(st.Self.Name), st.Self.IP)
	if st.DNSName != "" {
		self += sMuted.Render("  " + st.DNSName)
	}
	var info []string
	if st.RelayConnected {
		info = append(info, "中继 "+st.RelaySummary())
	} else {
		info = append(info, sDanger.Render("中继 未连接"))
	}
	if st.ListenPort != 0 {
		info = append(info, fmt.Sprintf("P2P UDP %d", st.ListenPort))
		info = append(info, "NAT "+natName(st.NAT))
		if st.IPv6 {
			info = append(info, "IPv6 可用")
		}
	}
	if st.PortMap != "" {
		info = append(info, "端口映射 "+st.PortMap)
	}
	out := line + "\n" + self + "\n" + sMuted.Render(strings.Join(info, "   "))
	if r := selfRoutes(st); r != "" {
		out += "\n" + r
	}
	return out
}

// selfRoutes 描述本机为其他设备转发的网段（子网路由）。
func selfRoutes(st *client.Status) string {
	var on, pending []string
	for _, r := range st.AdvertiseRoutes {
		if slices.Contains(st.Self.Routes, r) {
			on = append(on, r.String())
		} else {
			pending = append(pending, r.String())
		}
	}
	var parts []string
	if len(on) > 0 {
		parts = append(parts, "转发局域网 "+strings.Join(on, "、"))
	}
	if len(pending) > 0 {
		parts = append(parts, sRelay.Render("申请转发 "+strings.Join(pending, "、")+"，等待在网页上批准"))
	}
	return strings.Join(parts, "   ")
}

func (m *model) body() string {
	if m.st == nil && m.err == nil {
		return sMuted.Render("正在读取状态…")
	}
	if m.err != nil && !errors.Is(m.err, client.ErrNotRunning) {
		return sBox.Render("无法读取后台客户端状态：\n" + sDanger.Render(m.err.Error()))
	}
	if m.err != nil {
		hint := "后台客户端没有运行。\n\n安装为系统服务（开机自启）：  sudo meshnet install\n或在另一个终端前台运行：      sudo meshnet up"
		if runtime.GOOS == "windows" {
			hint = "后台客户端没有运行。\n\n在管理员命令提示符中执行：meshnet install\n或双击 MeshNet.bat 前台运行"
		}
		return sBox.Render(hint)
	}
	st := m.st
	switch st.State {
	case "needs_login":
		return sBox.Render("本设备还没有登录。\n\n按 " + sKey.Render("l") + " 在浏览器中登录并批准本设备\n还没有账号可以在打开的网页上注册")
	case "logging_in":
		return sBox.Render("请在浏览器中登录账号并批准本设备：\n\n" + sBold.Render(st.AuthURL) +
			"\n\n授权码  " + sBold.Render(st.AuthCode) + "\n\n" + sMuted.Render("按 l 重新打开浏览器"))
	case "stopped":
		return sBox.Render("已断开连接，其他设备暂时访问不到本机。\n\n按 " + sKey.Render("u") + " 重新连接")
	case "starting":
		msg := "正在连接服务器…"
		if st.Error != "" {
			msg = "连接失败，稍后自动重试：\n" + sDanger.Render(st.Error)
		}
		return sBox.Render(msg)
	}
	if len(st.Peers) == 0 {
		return sBox.Render("同账号下还没有其他设备。\n\n在另一台电脑上安装 MeshNet 并登录同一个账号，它就会出现在这里。")
	}
	return m.table()
}

func (m *model) table() string {
	headers := []string{"设备", "虚拟 IP", "域名", "系统", "连接", "收 / 发"}
	rows := make([][]string, 0, len(m.st.Peers))
	styles := make([]lipgloss.Style, 0, len(m.st.Peers))
	for _, p := range m.st.Peers {
		conn, st := connText(p)
		traffic := "—"
		if p.RxBytes+p.TxBytes > 0 {
			traffic = fmtBytes(p.RxBytes) + " / " + fmtBytes(p.TxBytes)
		}
		rows = append(rows, []string{p.Name, p.IP.String(), p.DNSName, osName(p.OS), conn, traffic})
		styles = append(styles, st)
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = lipgloss.Width(h)
	}
	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], lipgloss.Width(c))
		}
	}
	pad := func(s string, w int) string { return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s))) }
	var b strings.Builder
	for i, h := range headers {
		b.WriteString(sMuted.Render(pad(h, widths[i])) + "   ")
	}
	b.WriteString("\n")
	for ri, r := range rows {
		var line strings.Builder
		for i, c := range r {
			cell := pad(c, widths[i])
			if i == 4 {
				cell = styles[ri].Render(cell)
			}
			line.WriteString(cell + "   ")
		}
		l := line.String()
		if ri == m.cursor {
			// 选中行用反色显示（不带颜色）
			var plain strings.Builder
			for i, c := range r {
				plain.WriteString(pad(c, widths[i]) + "   ")
			}
			l = sSel.Render(plain.String())
		}
		b.WriteString(l + "\n")
	}
	// 其他设备转发的局域网
	var routes []string
	for _, p := range m.st.Peers {
		for _, r := range p.Routes {
			if r.Active {
				routes = append(routes, fmt.Sprintf("经 %s 访问局域网 %v", p.Name, r.Prefix))
			} else {
				routes = append(routes, sMuted.Render(fmt.Sprintf("%s 转发 %v（未使用：%s）", p.Name, r.Prefix, r.Note)))
			}
		}
	}
	if len(routes) > 0 {
		b.WriteString("\n" + strings.Join(routes, "\n") + "\n")
	}
	return b.String()
}

func connText(p client.PeerInfo) (string, lipgloss.Style) {
	switch p.Path {
	case "direct":
		name := "直连"
		if p.LAN {
			name = "局域网直连"
		}
		if p.Idle {
			return "空闲（上次" + name + "）", sMuted
		}
		s := fmt.Sprintf("%s %.1f ms", name, p.LatencyMs)
		if p.LossPct >= 1 {
			s += fmt.Sprintf(" 丢包 %.0f%%", p.LossPct)
		}
		return s, sDirect
	case "relay":
		if p.Idle {
			return "空闲", sMuted
		}
		if p.Addr != "" {
			return fmt.Sprintf("中继（直连丢包 %.0f%%）", p.LossPct), sRelay
		}
		return "中继", sRelay
	}
	s := "离线"
	if !p.LastSeen.IsZero() && p.LastSeen.Year() > 2000 {
		s += " · " + p.LastSeen.Local().Format("01-02 15:04")
	}
	return s, sMuted
}

func (m *model) footer() string {
	if m.confirm == "logout" {
		return sDanger.Render("确定注销本设备？设备会从网络中移除，需要重新登录。") + "  " + sKey.Render("y") + " 确定   其他键取消"
	}
	k := func(key, text string) string { return sKey.Render(key) + " " + sMuted.Render(text) }
	var keys []string
	if m.st != nil && m.err == nil {
		switch m.st.State {
		case "running", "starting":
			keys = append(keys, k("d", "断开"))
		case "stopped":
			keys = append(keys, k("u", "连接"))
		case "needs_login", "logging_in":
			keys = append(keys, k("l", "登录"))
		}
		if m.st.State == "running" && len(m.st.Peers) > 0 {
			keys = append(keys, k("↑↓", "选择"), k("p", "测延迟"), k("c", "复制 IP"), k("n", "复制域名"))
		}
		keys = append(keys, k("w", "网页面板"), k("f", "问题反馈"))
		if m.st.Update != nil {
			if m.st.CanInstall && update.Installable(m.st.Update) {
				keys = append(keys, k("v", "安装新版本"))
			} else {
				keys = append(keys, k("v", "下载新版本"))
			}
		}
		if m.st.State != "needs_login" {
			keys = append(keys, k("o", "注销"))
		}
	}
	keys = append(keys, k("q", "退出"))
	return strings.Join(keys, "   ")
}

// ---------- 工具 ----------

func natName(s string) string {
	switch s {
	case "none":
		return "无（公网 IP）"
	case "easy":
		return "锥型"
	case "hard":
		return "对称型"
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
	f, i := float64(n), 0
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// copyText 把文字放到系统剪贴板。
func copyText(s string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "windows":
		cmd = exec.Command("clip")
	default:
		if p, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.Command(p)
		} else if p, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.Command(p, "-selection", "clipboard")
		} else {
			return fmt.Errorf("没有找到 wl-copy 或 xclip")
		}
	}
	cmd.Stdin = strings.NewReader(s)
	return cmd.Run()
}
