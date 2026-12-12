package main

import (
	"os"

	"golang.org/x/sys/windows"
)

func isAdmin() bool { return windows.GetCurrentProcessToken().IsElevated() }

const adminHint = "需要管理员权限：请双击 MeshNet.bat（会自动请求管理员权限），或在“以管理员身份运行”的命令提示符中执行"

// openConsole 直接打开控制台输入，不受标准输入重定向影响。
func openConsole() (*os.File, error) { return os.OpenFile("CONIN$", os.O_RDWR, 0) }
