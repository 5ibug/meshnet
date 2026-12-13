package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/5ibug/meshnet/internal/update"
)

// selfUpdate 下载新版本，替换窗口程序所在目录中的文件（meshnet-gui.exe、meshnet.exe、wintun.dll 等），
// 返回启动新窗口程序的函数。运行中的程序不能覆盖，但可以改名：旧文件改名为 .old，下次启动时删除。
func selfUpdate(ctx context.Context, server string, info *update.Info) (func(show bool) error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	dir := filepath.Dir(exe)
	tmp, err := os.MkdirTemp(dir, ".update-")
	if err != nil {
		return nil, errManual(fmt.Sprintf("没有权限写入 %s", dir))
	}
	defer os.RemoveAll(tmp)
	pkg, err := update.Download(ctx, server, info, tmp)
	if err != nil {
		return nil, err
	}
	files := filepath.Join(tmp, "files")
	if err := update.Unpack(pkg, files); err != nil {
		return nil, err
	}
	gui, err := update.Find(files, "meshnet-gui.exe")
	if err != nil {
		return nil, err
	}
	src := filepath.Dir(gui)
	if err := update.CheckBinary(ctx, filepath.Join(src, "meshnet.exe"), info.Version); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	// 只替换内容有变化的文件（如 wintun.dll 通常不变）；窗口程序最后替换，前面失败时旧版本仍然完整可用
	for _, e := range entries {
		if e.Type().IsRegular() && e.Name() != "meshnet-gui.exe" {
			from, to := filepath.Join(src, e.Name()), filepath.Join(dir, e.Name())
			if update.SameContent(from, to) {
				continue
			}
			if err := update.ReplaceFile(from, to); err != nil {
				return nil, fmt.Errorf("替换 %s：%w", e.Name(), err)
			}
		}
	}
	target := filepath.Join(dir, "meshnet-gui.exe")
	if !update.SameContent(gui, target) {
		if err := update.ReplaceFile(gui, target); err != nil {
			return nil, fmt.Errorf("替换 meshnet-gui.exe：%w", err)
		}
	}
	return func(show bool) error {
		args := []string{"--wait-pid", strconv.Itoa(os.Getpid())}
		if show {
			args = append(args, "--show")
		}
		return exec.Command(target, args...).Start()
	}, nil
}

// waitPID 等待更新前的旧进程退出（最多 15 秒），之后新进程才能占用单实例锁。
func waitPID(pid int) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	windows.WaitForSingleObject(h, 15000)
}

// cleanupOld 删除上次更新时改名留下的旧文件，并更新“应用和功能”里登记的版本号。
func cleanupOld() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	for _, name := range []string{"meshnet-gui.exe", "meshnet.exe", "meshprobe.exe", "wintun.dll", "MeshNet.bat", "uninstall.exe"} {
		os.Remove(filepath.Join(dir, name+".old"))
	}
	syncInstalledVersion(dir)
}

// syncInstalledVersion 用安装程序安装、之后又在窗口程序里自动更新时，把登记的版本号改成当前版本。
func syncInstalledVersion(dir string) {
	if !update.Valid(version) {
		return
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\MeshNet`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	loc, _, err := k.GetStringValue("InstallLocation")
	if err != nil || !strings.EqualFold(filepath.Clean(loc), filepath.Clean(dir)) {
		return
	}
	if v, _, _ := k.GetStringValue("DisplayVersion"); v != version {
		k.SetStringValue("DisplayVersion", version)
	}
}
