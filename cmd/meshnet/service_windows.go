package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/5ibug/meshnet/internal/client"
)

const (
	serviceName    = "MeshNet"
	serviceDisplay = "MeshNet 虚拟网络"
)

// installDir 是安装为服务时客户端的固定位置：C:\Program Files\MeshNet
func installDir() string {
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return filepath.Join(pf, "MeshNet")
}

func serviceLogPath() string {
	return filepath.Join(filepath.Dir(client.DefaultStatePath()), "meshnet.log")
}

// runningAsService 在被 Windows 服务管理器启动时运行服务并返回 true。
func runningAsService() bool {
	is, err := svc.IsWindowsService()
	if err != nil || !is {
		return false
	}
	// 服务没有控制台：日志写到文件（超过 10MB 时清空重写）
	path := serviceLogPath()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if fi, err := os.Stat(path); err == nil && fi.Size() > 10<<20 {
		os.Remove(path)
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
		log.SetFlags(log.Ldate | log.Ltime)
	}
	if err := svc.Run(serviceName, &winService{}); err != nil {
		log.Printf("服务运行失败: %v", err)
	}
	return true
}

type winService struct{}

func (*winService) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		log.Printf("MeshNet 客户端 %s（系统服务）", version)
		o := client.Options{
			StatePath: client.DefaultStatePath(),
			MTU:       client.DefaultMTU,
			Version:   version,
			LocalAPI:  client.DefaultLocalAPI(),
		}
		runService(ctx, o)
	}()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-done:
				case <-time.After(15 * time.Second):
				}
				return false, 0
			}
		case <-done:
			return false, 0
		}
	}
}

func serviceInstalled() bool {
	m, err := mgr.Connect()
	if err != nil {
		return false
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return false
	}
	s.Close()
	return true
}

// stopService 停止服务并等待其退出（文件被占用时无法覆盖程序）。
func stopService(s *mgr.Service) {
	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return
	}
	s.Control(svc.Stop)
	for i := 0; i < 40; i++ {
		time.Sleep(500 * time.Millisecond)
		if st, err := s.Query(); err != nil || st.State == svc.Stopped {
			return
		}
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func installService(exe string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	// 已安装：先停止，才能覆盖程序文件
	existing, err := m.OpenService(serviceName)
	if err == nil {
		stopService(existing)
	}

	dir := installDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	bin := filepath.Join(dir, "meshnet.exe")
	srcDir := filepath.Dir(exe)
	if !samePath(srcDir, dir) {
		if err := copyFile(exe, bin); err != nil {
			return fmt.Errorf("复制 meshnet.exe: %w", err)
		}
		if err := copyFile(filepath.Join(srcDir, "wintun.dll"), filepath.Join(dir, "wintun.dll")); err != nil {
			return fmt.Errorf("复制 wintun.dll（需要和 meshnet.exe 放在同一目录）: %w", err)
		}
		fmt.Printf("已复制客户端到 %s\n", dir)
	}

	// 防火墙：允许 P2P 入站 UDP 与来自虚拟网段的 ping
	exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=MeshNet Service P2P").Run()
	exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=MeshNet Service P2P",
		"dir=in", "action=allow", "protocol=UDP", "program="+bin).Run()
	if exec.Command("netsh", "advfirewall", "firewall", "show", "rule", "name=MeshNet ICMP").Run() != nil {
		exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=MeshNet ICMP",
			"protocol=icmpv4:8,any", "dir=in", "action=allow", "remoteip=10.88.0.0/16").Run()
	}

	var s *mgr.Service
	if existing != nil {
		s = existing
		cfg, err := s.Config()
		if err != nil {
			return err
		}
		cfg.BinaryPathName = `"` + bin + `" up --service`
		cfg.StartType = mgr.StartAutomatic
		cfg.DisplayName = serviceDisplay
		if err := s.UpdateConfig(cfg); err != nil {
			return err
		}
	} else {
		s, err = m.CreateService(serviceName, bin, mgr.Config{
			DisplayName: serviceDisplay,
			Description: "MeshNet 客户端：把本机接入 MeshNet 虚拟网络",
			StartType:   mgr.StartAutomatic,
		}, "up", "--service")
		if err != nil {
			return err
		}
	}
	defer s.Close()
	// 意外退出后 5 秒自动重启
	s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 24*3600)
	if err := s.Start(); err != nil {
		return fmt.Errorf("启动服务: %w", err)
	}
	fmt.Printf("服务日志：%s\n", serviceLogPath())
	return nil
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return errors.New("没有安装系统服务")
	}
	defer s.Close()
	stopService(s)
	if err := s.Delete(); err != nil {
		return err
	}
	exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=MeshNet Service P2P").Run()
	removeInstalledFiles()
	return nil
}

// removeInstalledFiles 删除 installService 复制到 Program Files\MeshNet 的程序文件（本程序就在那里运行时保留）。
func removeInstalledFiles() {
	dir := installDir()
	if exe, err := os.Executable(); err == nil && samePath(filepath.Dir(exe), dir) {
		return
	}
	for _, name := range []string{"meshnet.exe", "wintun.dll", "meshnet.exe.old", "wintun.dll.old", "meshnet.exe.new"} {
		os.Remove(filepath.Join(dir, name))
	}
	if os.Remove(dir) == nil {
		fmt.Printf("已删除 %s\n", dir)
	}
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
