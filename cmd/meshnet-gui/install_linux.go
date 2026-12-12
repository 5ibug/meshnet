package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// installService 用 pkexec 弹出管理员授权并运行 meshnet install。
func installService() error {
	cli, err := cliPath()
	if err != nil {
		return err
	}
	out, err := exec.Command("pkexec", cli, "install", "--operator", strconv.Itoa(os.Getuid())).CombinedOutput()
	if err != nil {
		return fmt.Errorf("安装后台服务失败: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
