package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// installService 用系统的管理员授权对话框运行 meshnet install，并把当前用户记为可控制客户端的用户。
func installService() error {
	cli, err := cliPath()
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("%s install --operator %d", shellQuote(cli), os.Getuid())
	script := fmt.Sprintf("do shell script %s with administrator privileges with prompt %s",
		appleString(cmd), appleString("MeshNet 需要安装后台服务来创建虚拟网卡。"))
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

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func appleString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
