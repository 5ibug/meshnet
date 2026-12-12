package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/5ibug/meshnet/internal/update"
)

// selfUpdate 下载新版本的 MeshNet.app，替换正在运行的 .app，返回重新打开它的函数。
func selfUpdate(ctx context.Context, server string, info *update.Info) (func(show bool) error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	app := filepath.Dir(filepath.Dir(filepath.Dir(exe))) // …/MeshNet.app/Contents/MacOS/meshnet-gui
	if filepath.Ext(app) != ".app" {
		return nil, errManual("窗口程序不在 .app 中运行")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(app), ".MeshNet-update-")
	if err != nil {
		return nil, errManual(fmt.Sprintf("没有权限写入 %s", filepath.Dir(app)))
	}
	defer os.RemoveAll(tmp)
	pkg, err := update.Download(ctx, server, info, tmp)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(tmp, "files")
	// 用系统的 ditto 解压，保留 .app 的签名和属性
	if out, err := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", pkg, dir).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("解压安装包失败：%v %s", err, strings.TrimSpace(string(out)))
	}
	newApp, err := update.FindDir(dir, "MeshNet.app")
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(newApp, "Contents", "MacOS", "meshnet-gui")); err != nil {
		return nil, errors.New("安装包中的 MeshNet.app 不完整")
	}
	if err := update.CheckBinary(ctx, filepath.Join(newApp, "Contents", "MacOS", "meshnet"), info.Version); err != nil {
		return nil, err
	}
	exec.Command("/usr/bin/xattr", "-dr", "com.apple.quarantine", newApp).Run()
	old := filepath.Join(tmp, "old.app")
	if err := os.Rename(app, old); err != nil {
		return nil, fmt.Errorf("替换 %s：%w", app, err)
	}
	if err := os.Rename(newApp, app); err != nil {
		os.Rename(old, app)
		return nil, fmt.Errorf("替换 %s：%w", app, err)
	}
	return func(show bool) error {
		args := []string{"-n", app, "--args", "--wait-pid", strconv.Itoa(os.Getpid())}
		if show {
			args = append(args, "--show")
		}
		return exec.Command("/usr/bin/open", args...).Run()
	}, nil
}

// waitPID 等待更新前的旧进程退出（最多 15 秒），之后新进程才能占用单实例锁。
func waitPID(pid int) {
	for i := 0; i < 150; i++ {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func cleanupOld() {}
