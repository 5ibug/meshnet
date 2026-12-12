//go:build !windows

package main

import "os"

func isAdmin() bool { return os.Geteuid() == 0 }

const adminHint = "需要 root 权限：请用 sudo 运行"

// openConsole 直接打开当前终端，不受标准输入重定向影响。
func openConsole() (*os.File, error) { return os.OpenFile("/dev/tty", os.O_RDWR, 0) }
