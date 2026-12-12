package main

import (
	"os"
	"os/exec"
	"runtime"
)

// openBrowser 尝试用默认浏览器打开网址，失败时静默忽略（网址已打印在终端里）。
// 客户端通常经 sudo 以 root 运行：此时以原用户身份打开，浏览器才会出现在用户的桌面上。
func openBrowser(url string) {
	var name string
	var args []string
	switch runtime.GOOS {
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", url}
	case "darwin":
		name, args = "open", []string{url}
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return // 没有图形界面
		}
		name, args = "xdg-open", []string{url}
	}
	if u := os.Getenv("SUDO_USER"); u != "" && u != "root" && runtime.GOOS != "windows" {
		args = append([]string{"-u", u, name}, args...)
		name = "sudo"
	}
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = nil, nil
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}
