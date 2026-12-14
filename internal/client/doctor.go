package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"time"
)

// 网络诊断：根据本机客户端的状态逐项检查，给出结论和建议。meshnet doctor 与桌面客户端的“网络诊断”共用。
//
// 报告只包含设备名、虚拟 IP、账号和服务器地址等排查需要的信息，不含令牌、密钥和公网 IP，可以直接发给管理员。

// 检查结果的级别
const (
	CheckOK   = "ok"   // 正常
	CheckWarn = "warn" // 能用，但有问题或可以改进
	CheckFail = "fail" // 有故障
	CheckInfo = "info" // 仅供参考
	CheckSkip = "skip" // 前面的检查失败，没有检查
)

// Check 是一项检查的结果。
type Check struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Level   string   `json:"level"`
	Summary string   `json:"summary"`
	Details []string `json:"details,omitempty"`
	Hint    string   `json:"hint,omitempty"` // 建议的处理办法
}

// DiagReport 是一次诊断的结果。
type DiagReport struct {
	Time    time.Time `json:"time"`
	OS      string    `json:"os"`
	Version string    `json:"version,omitempty"`
	Checks  []Check   `json:"checks"`
}

// Failed 报告是否有检查失败。
func (r *DiagReport) Failed() bool {
	return slices.ContainsFunc(r.Checks, func(c Check) bool { return c.Level == CheckFail })
}

// Text 把报告格式化为纯文本（命令行输出、复制给管理员）。
func (r *DiagReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "MeshNet 网络诊断  %s  %s", r.Time.Local().Format("2006-01-02 15:04:05"), r.OS)
	if r.Version != "" {
		fmt.Fprintf(&b, "  客户端 %s", r.Version)
	}
	b.WriteString("\n\n")
	marks := map[string]string{CheckOK: "✓", CheckWarn: "!", CheckFail: "✗", CheckInfo: "·", CheckSkip: "-"}
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "%s %s：%s\n", marks[c.Level], c.Name, c.Summary)
		for _, d := range c.Details {
			fmt.Fprintf(&b, "    %s\n", d)
		}
		if c.Hint != "" {
			fmt.Fprintf(&b, "    建议：%s\n", c.Hint)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// Diagnose 查询本机客户端（lc 为 nil 时用默认地址）并逐项检查。resolve 用来测试 MagicDNS，为 nil 时用系统解析器。
func Diagnose(ctx context.Context, lc *LocalClient, resolve func(ctx context.Context, host string) ([]string, error)) *DiagReport {
	if lc == nil {
		lc = &LocalClient{}
	}
	if resolve == nil {
		resolve = net.DefaultResolver.LookupHost
	}
	r := &DiagReport{Time: time.Now(), OS: runtime.GOOS + "/" + runtime.GOARCH}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	st, err := lc.Status(sctx)
	cancel()
	if err != nil {
		c := Check{ID: "service", Name: "后台服务", Level: CheckFail}
		if errors.Is(err, ErrNotRunning) {
			c.Summary = "没有运行"
			c.Hint = serviceHint()
		} else {
			c.Summary = "无法查询状态：" + err.Error()
			c.Hint = "重新启动后台服务；问题依旧时请把这份报告发给管理员"
		}
		r.Checks = append(r.Checks, c, skipped("login", "登录与连接"))
		return r
	}
	r.Version = st.Version
	r.Checks = append(r.Checks, diagnoseStatus(ctx, st, resolve)...)
	return r
}

func skipped(id, name string) Check {
	return Check{ID: id, Name: name, Level: CheckSkip, Summary: "未检查（需要先解决上面的问题）"}
}

func serviceHint() string {
	switch runtime.GOOS {
	case "windows":
		return "在 MeshNet 窗口里点“安装并启动后台服务”，或以管理员身份运行 meshnet install"
	case "darwin":
		return "打开 MeshNet 应用按提示安装后台服务，或在终端运行 sudo meshnet install"
	default:
		return "运行 sudo meshnet install 安装并启动后台服务"
	}
}

// diagnoseStatus 根据客户端状态生成各项检查（拆出来便于测试）。
func diagnoseStatus(ctx context.Context, st *Status, resolve func(ctx context.Context, host string) ([]string, error)) []Check {
	var out []Check
	ver := Check{ID: "version", Name: "客户端版本", Level: CheckOK, Summary: st.Version}
	if st.Update != nil {
		ver.Level, ver.Summary = CheckWarn, fmt.Sprintf("%s，有新版本 %s", st.Version, st.Update.Version)
		ver.Hint = "更新到最新版本（窗口里点“更新”，或运行 meshnet update）"
	}
	out = append(out, Check{ID: "service", Name: "后台服务", Level: CheckOK, Summary: "正在运行"}, ver)

	login := Check{ID: "login", Name: "登录与连接"}
	switch st.State {
	case "running":
		login.Level, login.Summary = CheckOK, fmt.Sprintf("已连接，账号 %s，本机 %s（%s）", st.User, st.Self.Name, st.Self.IP)
		login.Details = []string{"服务器 " + st.Server}
	case "needs_login":
		login.Level, login.Summary, login.Hint = CheckFail, "还没有登录", "在 MeshNet 窗口里登录，或运行 meshnet up"
	case "logging_in":
		login.Level, login.Summary, login.Hint = CheckWarn, "等待在浏览器中批准登录", "在浏览器里打开登录页面并批准本设备"
	case "stopped":
		login.Level, login.Summary, login.Hint = CheckWarn, "已断开", "在 MeshNet 窗口里点“连接”，或运行 meshnet up"
	default:
		login.Level, login.Summary = CheckWarn, "正在连接"
		if st.Error != "" {
			login.Level, login.Summary = CheckFail, "连接失败："+st.Error
			login.Hint = "检查本机能否上网、服务器地址是否正确；客户端会自动重试"
		}
	}
	out = append(out, login)
	if st.State != "running" {
		for _, c := range [][2]string{{"server", "服务器连接"}, {"relay", "中继服务器"}, {"config", "网络配置"}, {"dns", "MagicDNS"}, {"nat", "直连条件"}, {"peers", "其他设备"}} {
			out = append(out, skipped(c[0], c[1]))
		}
		return out
	}

	srv := Check{ID: "server", Name: "服务器连接", Level: CheckOK, Summary: "同步正常"}
	if st.SyncError != "" {
		srv.Level, srv.Summary = CheckFail, "同步失败："+st.SyncError
		srv.Hint = "检查本机网络；如果其他设备也连不上，可能是服务器故障，请联系管理员"
		if !st.LastSync.IsZero() {
			srv.Details = []string{"最近一次同步成功：" + st.LastSync.Local().Format("01-02 15:04:05")}
		}
	}
	out = append(out, srv)

	rel := Check{ID: "relay", Name: "中继服务器", Level: CheckOK, Summary: "已连接"}
	for _, rg := range st.Relays {
		d := rg.Name
		switch {
		case rg.Connected && rg.LatencyMs > 0:
			d += fmt.Sprintf("：已连接，%d ms", int(rg.LatencyMs+0.5))
		case rg.Connected:
			d += "：已连接"
		default:
			d += "：未连接"
		}
		if rg.Home {
			d += "（常驻）"
		}
		rel.Details = append(rel.Details, d)
	}
	if !st.RelayConnected {
		rel.Level, rel.Summary = CheckFail, "没有连接"
		rel.Hint = "没能直连的设备之间会无法通信。检查本机网络或防火墙是否拦截了到服务器的连接"
	}
	out = append(out, rel)

	cfg := Check{ID: "config", Name: "网络配置", Level: CheckOK, Summary: "已全部生效"}
	if st.ApplyError != "" {
		cfg.Level, cfg.Summary = CheckWarn, "部分没有生效："+st.ApplyError
		cfg.Hint = "客户端会自动重试；问题持续时，检查本机是否有其他 VPN 或安全软件占用了相同网段"
	}
	out = append(out, cfg)

	out = append(out, checkDNS(ctx, st, resolve))
	out = append(out, checkNAT(st))
	out = append(out, checkPeers(st))
	return out
}

func checkDNS(ctx context.Context, st *Status, resolve func(ctx context.Context, host string) ([]string, error)) Check {
	c := Check{ID: "dns", Name: "MagicDNS"}
	if st.MagicDNSError != "" {
		c.Level, c.Summary = CheckWarn, "系统没有启用 .mesh 域名："+st.MagicDNSError
		c.Hint = "暂时用虚拟 IP 访问其他设备；重新启动后台服务后再试"
		return c
	}
	if st.DNSName == "" {
		c.Level, c.Summary = CheckInfo, "本机没有域名（设备名不能作为域名）"
		return c
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := resolve(rctx, st.DNSName)
	switch {
	case err != nil:
		c.Level, c.Summary = CheckWarn, fmt.Sprintf("解析 %s 失败：%v", st.DNSName, err)
		c.Hint = "暂时用虚拟 IP 访问其他设备。本机如果开着其他 VPN 或自定义 DNS 软件，可能会接管域名解析"
	case !slices.Contains(addrs, st.Self.IP.String()):
		c.Level, c.Summary = CheckWarn, fmt.Sprintf("%s 解析到了 %s，应为 %s", st.DNSName, strings.Join(addrs, ", "), st.Self.IP)
		c.Hint = "本机的 DNS 设置可能被其他软件改过；暂时用虚拟 IP 访问其他设备"
	default:
		c.Level, c.Summary = CheckOK, fmt.Sprintf("%s → %s", st.DNSName, st.Self.IP)
	}
	return c
}

func checkNAT(st *Status) Check {
	c := Check{ID: "nat", Name: "直连条件"}
	switch st.NAT {
	case "none":
		c.Level, c.Summary = CheckOK, "本机有公网 IP，容易直连"
	case "easy":
		c.Level, c.Summary = CheckOK, "锥型 NAT，容易直连"
	case "hard":
		c.Level, c.Summary = CheckWarn, "对称型 NAT，和同样处在对称型 NAT 后的设备只能经中继"
		c.Hint = "在路由器上开启 UPnP 或 NAT-PMP，或给本机设置端口转发"
	default:
		c.Level, c.Summary = CheckInfo, "还没有检测出 NAT 类型"
	}
	if st.PortMap != "" {
		c.Details = append(c.Details, "路由器端口映射："+st.PortMap)
		if c.Level == CheckWarn {
			c.Level, c.Hint = CheckOK, ""
		}
	}
	if st.IPv6 {
		c.Details = append(c.Details, "IPv6 可用")
	}
	return c
}

func checkPeers(st *Status) Check {
	c := Check{ID: "peers", Name: "其他设备"}
	var online, direct, idle int
	var relayed []string
	for _, p := range st.Peers {
		if !p.Online {
			continue
		}
		online++
		line := fmt.Sprintf("%s（%s）：", p.Name, p.IP)
		switch {
		case p.Path == "direct":
			direct++
			switch {
			case p.Idle && p.LAN:
				line += "空闲（上次局域网直连）"
			case p.Idle:
				line += "空闲（上次直连）"
			case p.LAN:
				line += "局域网直连"
			default:
				line += "直连"
			}
			if p.LatencyMs > 0 {
				line += fmt.Sprintf("，%d ms", int(p.LatencyMs+0.5))
			}
		case p.Idle:
			idle++
			line += "空闲（没有流量）"
		default:
			relayed = append(relayed, p.Name)
			line += "中继"
		}
		if p.LossPct >= 1 {
			line += fmt.Sprintf("，丢包 %d%%", int(p.LossPct+0.5))
		}
		c.Details = append(c.Details, line)
	}
	switch {
	case len(st.Peers) == 0:
		c.Level, c.Summary = CheckInfo, "账号下没有其他设备"
	case online == 0:
		c.Level, c.Summary = CheckInfo, fmt.Sprintf("%d 台设备都不在线", len(st.Peers))
	case len(relayed) == 0 && idle == 0:
		c.Level, c.Summary = CheckOK, fmt.Sprintf("%d 台在线，全部直连", online)
	case len(relayed) == 0:
		c.Level, c.Summary = CheckOK, fmt.Sprintf("%d 台在线，%d 台直连，%d 台空闲（没有流量，通信时自动打洞）", online, direct, idle)
	default:
		c.Level = CheckWarn
		c.Summary = fmt.Sprintf("%d 台在线，%d 台直连，%d 台经中继（%s）", online, direct, len(relayed), strings.Join(relayed, "、"))
		if idle > 0 {
			c.Summary += fmt.Sprintf("，%d 台空闲", idle)
		}
		c.Hint = "经中继也能正常使用，但速度和延迟受中继影响。可以在两端的路由器上开启 UPnP 帮助直连"
	}
	return c
}
