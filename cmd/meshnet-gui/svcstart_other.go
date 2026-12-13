//go:build !windows

package main

// startService 只在 Windows 上自动启动已安装但停止的后台服务（macOS / Linux 的服务管理器会自动拉起）。
func startService() (string, error) { return "", nil }
