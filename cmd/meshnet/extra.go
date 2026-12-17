package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// cmdPing 延迟检测：指定设备时实时测量本机到它的延迟；不指定时测量到所有在线设备，并列出其他设备之间的连接情况。
func cmdPing(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	count := fs.Int("c", 5, "探测包个数（1-20）")
	fs.Parse(reorderFlags(args))
	lc := &client.LocalClient{}
	if fs.NArg() > 0 {
		r, err := lc.Ping(ctx, fs.Arg(0), *count)
		if err != nil {
			return err
		}
		printPing(r, true)
		return nil
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return err
	}
	if st.State != "running" {
		return errors.New("还没有连接")
	}
	n := 0
	for _, p := range st.Peers {
		if !p.Online {
			continue
		}
		r, err := lc.Ping(ctx, p.IP.String(), min(*count, 3))
		if err != nil {
			fmt.Printf("%-20s 检测失败: %v\n", p.Name, err)
			continue
		}
		printPing(r, false)
		n++
	}
	if n == 0 {
		fmt.Println("没有在线的其他设备")
	}
	links, err := lc.Links(ctx)
	if err != nil {
		return nil // 旧版服务器没有 /api/links
	}
	names := map[string]string{}
	for _, d := range links.Devices {
		names[d.ID] = d.Name
	}
	var lines []string
	for _, l := range links.Links {
		if names[l.From] == st.Self.Name || names[l.To] == st.Self.Name {
			continue
		}
		lines = append(lines, fmt.Sprintf("  %s → %s  %s", names[l.From], names[l.To], linkText(l)))
	}
	if len(lines) > 0 {
		fmt.Println("\n其他设备之间（各设备最近一次上报）：")
		fmt.Println(strings.Join(lines, "\n"))
	}
	return nil
}

func printPing(r *client.PingResult, detail bool) {
	path := map[string]string{"direct": "直连", "relay": "中继", "offline": "离线"}[r.Path]
	if r.Path == "direct" && r.LAN {
		path = "直连（局域网）"
	}
	if r.Path == "relay" && r.Relay != "" {
		path = "中继（" + r.Relay + "）"
	}
	if r.Error != "" {
		fmt.Printf("%-20s %s\n", r.Peer, r.Error)
		return
	}
	if r.Recv == 0 {
		fmt.Printf("%-20s %-15v 超时（%d 个探测包全部丢失）  %s\n", r.Peer, r.IP, r.Sent, path)
		return
	}
	fmt.Printf("%-20s %-15v 平均 %.1fms（%.1f–%.1f）丢包 %.0f%%  %s\n", r.Peer, r.IP, r.AvgMs, r.MinMs, r.MaxMs, r.LossPct, path)
	if detail {
		for i, v := range r.RTTs {
			if v < 0 {
				fmt.Printf("  #%d 超时\n", i+1)
			} else {
				fmt.Printf("  #%d %.2fms\n", i+1, v)
			}
		}
	}
}

func linkText(l protocol.LinkStatus) string {
	var s string
	switch {
	case l.Direct && l.LAN:
		s = "直连（局域网）"
	case l.Direct:
		s = "直连"
	case l.Relay != "":
		s = "中继（" + l.Relay + "）"
	default:
		s = "中继"
	}
	if l.LatencyMs > 0 {
		s += fmt.Sprintf("  %.0fms", l.LatencyMs)
	}
	if l.LossPct > 0 {
		s += fmt.Sprintf("  丢包 %.0f%%", l.LossPct)
	}
	if l.Idle {
		s += "（空闲）"
	}
	return s
}

// cmdMessages 消息中心：列出公告，--read 标记全部已读。
func cmdMessages(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("messages", flag.ExitOnError)
	read := fs.Bool("read", false, "把全部公告标记为已读")
	fs.Parse(args)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	lc := &client.LocalClient{}
	r, err := lc.Messages(ctx)
	if err != nil {
		return err
	}
	if len(r.Messages) == 0 {
		fmt.Println("没有消息")
		return nil
	}
	for _, m := range r.Messages {
		mark := "  "
		if !m.Read {
			mark = "● "
		}
		kind := ""
		if m.Kind == protocol.MessagePopup {
			kind = "【公告】"
		}
		fmt.Printf("%s%s%s  %s\n", mark, kind, m.Title, m.Time.Local().Format("2006-01-02 15:04"))
		for _, line := range strings.Split(strings.TrimSpace(m.Body), "\n") {
			fmt.Println("    " + line)
		}
		fmt.Println()
	}
	if *read {
		if _, err := lc.MarkRead(ctx, nil); err != nil {
			return err
		}
		fmt.Println("已全部标记为已读")
	} else if r.Unread > 0 {
		fmt.Printf("%d 条未读（● 标记），meshnet messages --read 标记为已读\n", r.Unread)
	}
	return nil
}

// cmdFeedback 打开问题反馈页面。
func cmdFeedback() error {
	fmt.Println("问题反馈：" + protocol.FeedbackURL)
	if os.Getenv("SSH_CONNECTION") == "" {
		openBrowser(protocol.FeedbackURL)
	}
	return nil
}

// reorderFlags 让 "meshnet ping nas -c 3" 与 "meshnet ping -c 3 nas" 等价（flag 包遇到第一个非选项参数就停止解析）。
func reorderFlags(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}
