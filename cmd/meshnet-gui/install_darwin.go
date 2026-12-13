package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// installService 用系统的管理员授权对话框运行 meshnet install，并把当前用户记为可控制客户端的用户。
func installService() error {
	return installServicePrompt("MeshNet 需要安装后台服务来创建虚拟网卡。")
}

// installServicePrompt 同 installService，prompt 是授权对话框里的说明。
// 已安装时 meshnet install 会用 .app 自带的新程序替换旧的后台服务并重新启动。
func installServicePrompt(prompt string) error {
	cli, err := cliPath()
	if err != nil {
		return err
	}
	clearQuarantine(cli)
	cmd := fmt.Sprintf("%s install --operator %d", shellQuote(cli), os.Getuid())
	script := fmt.Sprintf("do shell script %s with administrator privileges with prompt %s",
		appleString(cmd), appleString(prompt))
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "-128") {
			return fmt.Errorf("已取消")
		}
		return fmt.Errorf("安装后台服务失败: %s", msg)
	}
	return nil
}

// clearQuarantine 去掉本 .app 的隔离标记（从网页下载的 DMG / zip 拖进来的应用带有它）。
// 窗口程序能运行说明用户已经允许打开这个应用；不去掉的话，系统可能直接拒绝运行
// .app 里自带的命令行程序（只有临时签名），导致安装后台服务失败。
func clearQuarantine(cli string) {
	app := filepath.Dir(filepath.Dir(filepath.Dir(cli))) // …/MeshNet.app/Contents/MacOS/meshnet
	if filepath.Ext(app) != ".app" {
		return
	}
	exec.Command("/usr/bin/xattr", "-dr", "com.apple.quarantine", app).Run()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func appleString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
