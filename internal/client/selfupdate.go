package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/5ibug/meshnet/internal/update"
)

// 自动安装更新：后台服务（root / SYSTEM）下载新版本、替换自己的程序，然后退出，
// 由服务管理器（systemd、launchd、Windows 服务的失败重启）用新程序拉起。
// 窗口程序（macOS .app、Windows meshnet-gui.exe）由它自己更新，见 cmd/meshnet-gui。

// ErrRestart 表示后台服务已经安装了新版本，需要退出后由服务管理器重新启动。
var ErrRestart = errors.New("已安装新版本，需要重新启动")

// restartTimeout 是装好新版本后等待正常退出的最长时间。退出时关闭网络等步骤万一卡住，
// 进程一直不退出，服务管理器认为服务仍在运行，就不会用新程序重启，本机从此失联。
const restartTimeout = 20 * time.Second

// installExtras 是和客户端程序放在一起、需要一起更新的文件。
func installExtras() []string {
	if runtime.GOOS == "windows" {
		return []string{"wintun.dll"}
	}
	return nil
}

// canInstall 判断本进程能否自动安装更新：系统服务、正式版本、支持的系统。
func (b *Backend) canInstall() bool {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		return false
	}
	return b.o.Service && update.Valid(b.o.Version)
}

func (b *Backend) serverURL() string {
	if st, err := LoadState(b.o.StatePath); err == nil && st.Server != "" {
		return st.Server
	}
	return DefaultServer
}

// InstallUpdate 在后台检查并安装最新版本，安装成功后重启服务。返回要安装的版本。
func (b *Backend) InstallUpdate(ctx context.Context) (string, error) {
	if !b.canInstall() {
		if !b.o.Service {
			return "", errors.New("只有后台服务可以自动安装更新；前台运行时请用管理员权限执行 meshnet update")
		}
		return "", errors.New("开发版本（" + b.o.Version + "）不能自动更新")
	}
	b.mu.Lock()
	if b.installing != "" {
		v := b.installing
		b.mu.Unlock()
		return v, nil
	}
	b.mu.Unlock()

	server := b.serverURL()
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	info, err := update.Check(cctx, server, b.o.Version)
	cancel()
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", errors.New("已经是最新版本 " + b.o.Version)
	}
	if !update.Installable(info) {
		return "", update.ErrNoPackage
	}
	b.mu.Lock()
	if b.installing != "" {
		v := b.installing
		b.mu.Unlock()
		return v, nil
	}
	b.installing, b.installErr, b.upd = info.Version, "", info
	b.mu.Unlock()
	go b.install(server, info)
	return info.Version, nil
}

func (b *Backend) install(server string, info *update.Info) {
	b.logf("开始安装新版本 %s", info.Version)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	err := b.installFn(ctx, server, info)
	if err != nil {
		b.logf("安装新版本 %s 失败: %v", info.Version, err)
		b.mu.Lock()
		b.installing, b.installErr = "", err.Error()
		b.mu.Unlock()
		return
	}
	b.logf("已安装新版本 %s，重新启动后台服务", info.Version)
	if b.o.OnRestart != nil {
		b.o.OnRestart()
	}
	b.mu.Lock()
	b.restarting = true
	quit := b.quit
	b.exitTimer = time.AfterFunc(restartTimeout, func() {
		b.logf("退出超时，强制退出以便用新版本重新启动")
		os.Exit(75)
	})
	b.mu.Unlock()
	if quit != nil {
		time.AfterFunc(300*time.Millisecond, quit) // 让正在查询状态的界面先拿到结果
	}
}

// installBinary 是默认的安装方法：替换正在运行的程序。
func (b *Backend) installBinary(ctx context.Context, server string, info *update.Info) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	// 下载和解压的临时目录必须只有管理员能写，否则普通用户可以在校验后、替换前调换文件：
	// Unix 上用状态文件目录（root 所有）；Windows 上 ProgramData 默认允许普通用户创建文件，
	// 改用程序所在目录（Program Files，只有管理员能写）。
	work := filepath.Dir(b.o.StatePath)
	if runtime.GOOS == "windows" {
		work = filepath.Dir(exe)
	}
	return update.InstallBinary(ctx, server, info, work, exe, installExtras()...)
}

// cleanupOld 删除上次更新时留下的旧文件（Windows）。
func (b *Backend) cleanupOld() {
	if runtime.GOOS != "windows" || !b.o.Service {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	files := []string{exe}
	for _, e := range installExtras() {
		files = append(files, filepath.Join(filepath.Dir(exe), e))
	}
	update.CleanupOld(files...)
}

// autoInstall 在开启自动更新时安装 info（由 updateLoop 调用）。
func (b *Backend) autoInstall(ctx context.Context, info *update.Info) {
	st, err := LoadState(b.o.StatePath)
	if err != nil || !st.AutoUpdate || !b.canInstall() || !update.Installable(info) {
		return
	}
	b.mu.Lock()
	failed := b.installErr != "" && b.failedVersion == info.Version
	b.mu.Unlock()
	if failed {
		return // 同一个版本安装失败过：等有更新的版本或手动安装
	}
	b.logf("自动更新已开启，安装新版本 %s", info.Version)
	if _, err := b.InstallUpdate(ctx); err != nil {
		b.logf("自动更新失败: %v", err)
	}
	b.mu.Lock()
	b.failedVersion = info.Version
	b.mu.Unlock()
}
