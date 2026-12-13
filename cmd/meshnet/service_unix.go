//go:build !windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// 安装为系统服务时把客户端复制到固定位置，避免用户删除解压目录后服务失效。
const installedBin = "/usr/local/bin/meshnet"

func runningAsService() bool { return false }

// cmdRestartService 只在 Windows 上使用（见 service_windows.go）。
func cmdRestartService([]string) error { return fmt.Errorf("restart-service 只用于 Windows") }

// installBinary 把当前程序复制到 installedBin（先写临时文件再改名，运行中的旧版本不受影响）。
func installBinary(exe string) error {
	if abs, err := filepath.EvalSymlinks(exe); err == nil {
		exe = abs
	}
	if exe == installedBin {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(installedBin), 0o755); err != nil {
		return err
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := installedBin + ".new"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, installedBin); err != nil {
		return err
	}
	fmt.Printf("已复制客户端到 %s\n", installedBin)
	return nil
}
