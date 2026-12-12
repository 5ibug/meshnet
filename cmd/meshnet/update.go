package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/update"
)

// cmdUpdate 安装最新版本：后台服务在运行时由它下载安装并自动重启；否则直接替换本程序。
func cmdUpdate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	statePath := fs.String("state", client.DefaultStatePath(), "状态文件路径")
	fs.Parse(args)
	if !update.Valid(version) {
		return fmt.Errorf("开发版本（%s）不能自动更新", version)
	}
	lc := &client.LocalClient{}
	st, err := lc.Status(ctx)
	if err == nil && st.CanInstall {
		return updateService(ctx, lc, st.Version)
	}
	running := err == nil
	exe, err := updateSelf(ctx, *statePath)
	if err != nil || exe == "" {
		return err
	}
	// 旧版本的后台服务不能自己安装更新：替换程序后重新安装服务（复制程序并重启）
	if serviceInstalled() {
		if err := installService(exe); err != nil {
			return fmt.Errorf("重新启动后台服务失败: %w", err)
		}
		fmt.Println("后台服务已用新版本重新启动。")
	} else if running {
		fmt.Println("请重新运行 meshnet up 使用新版本。")
	}
	return nil
}

// updateService 让后台服务安装新版本，并等待它用新版本重新启动。
func updateService(ctx context.Context, lc *client.LocalClient, old string) error {
	v, err := lc.InstallUpdate(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("后台服务正在下载并安装 %s…\n", v)
	deadline := time.Now().Add(16 * time.Minute)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		st, err := lc.Status(qctx)
		cancel()
		switch {
		case err != nil:
			// 正在重新启动
		case update.Compare(st.Version, old) > 0:
			fmt.Printf("已更新到 %s，后台服务已重新启动。\n", st.Version)
			return nil
		case st.Installing == "" && st.InstallError != "":
			return errors.New(st.InstallError)
		}
	}
	return errors.New("等待后台服务重新启动超时，请用 meshnet status 查看")
}

// updateSelf 直接替换本程序（后台服务没有运行或者是不能自己更新的旧版本时），返回替换的程序路径；
// 已经是最新版本时返回空串。
func updateSelf(ctx context.Context, statePath string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	if strings.Contains(exe, ".app/Contents/") {
		return "", errors.New("这是 MeshNet.app 里的命令行程序，请在 MeshNet 窗口中更新")
	}
	server := client.DefaultServer
	if st, err := client.LoadState(statePath); err == nil && st.Server != "" {
		server = st.Server
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	info, err := update.Check(cctx, server, version)
	cancel()
	if err != nil {
		return "", err
	}
	if info == nil {
		fmt.Println("已经是最新版本", version)
		return "", nil
	}
	if !update.Installable(info) {
		return "", fmt.Errorf("%s 没有适合本机的安装包，请打开 %s 下载", info.Version, info.PageURL)
	}
	if err := writable(filepath.Dir(exe)); err != nil || (serviceInstalled() && !isAdmin()) {
		return "", fmt.Errorf("没有权限替换 %s 和重启后台服务，%s", exe, adminHint)
	}
	fmt.Printf("正在下载并安装 %s…\n", info.Version)
	extras := []string(nil)
	if filepath.Ext(exe) == ".exe" {
		extras = []string{"wintun.dll"}
	}
	if err := update.InstallBinary(ctx, server, info, "", exe, extras...); err != nil {
		return "", err
	}
	fmt.Printf("已更新到 %s：%s\n", info.Version, exe)
	return exe, nil
}

func writable(dir string) error {
	f, err := os.CreateTemp(dir, ".meshnet-write-test-")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}
