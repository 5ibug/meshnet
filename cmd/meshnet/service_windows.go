package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/update"
)

const (
	serviceName    = "MeshNet"
	serviceDisplay = "MeshNet 虚拟网络"

	// restartExitCode 是自动更新后退出时报告的服务退出码（非 0，服务管理器据此按失败重启）
	restartExitCode = 75

	// serviceSDDL 是服务的访问权限：在系统默认权限的基础上，允许本机登录的用户（IU）启动服务（RP），
	// 这样窗口程序发现服务停了可以直接启动，不用弹管理员授权。停止、修改服务仍然只有管理员可以。
	serviceSDDL = "D:(A;;CCLCSWRPWPDTLOCRRC;;;SY)(A;;CCDCLCSWRPWPDTLOCRSDRCWDWO;;;BA)(A;;CCLCSWRPLOCRRC;;;IU)(A;;CCLCSWLOCRRC;;;SU)"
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
	// 旧版本安装的服务没有下面这些设置（允许普通用户启动、退出码非 0 时也重启）：每次启动时补上
	go func() {
		if err := configureInstalledService(); err != nil {
			log.Printf("更新服务设置失败: %v", err)
		}
	}()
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
	restart := false
	go func() {
		defer close(done)
		log.Printf("MeshNet 客户端 %s（系统服务）", version)
		o := client.Options{
			StatePath: client.DefaultStatePath(),
			MTU:       client.DefaultMTU,
			Version:   version,
			LocalAPI:  client.DefaultLocalAPI(),
			OnRestart: spawnRestarter,
		}
		restart = errors.Is(runService(ctx, o), client.ErrRestart)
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
			if restart {
				// 以非 0 退出码报告停止：服务设置了"出错停止时也执行恢复操作"，服务管理器会重启服务；
				// spawnRestarter 启动的进程也会在本进程退出后启动服务，两者谁先到都可以
				log.Printf("已安装新版本，退出后重新启动服务")
				return true, restartExitCode
			}
			return false, 0
		}
	}
}

// spawnRestarter 在自动更新装好新版本后，启动一个独立进程（新版本的 meshnet.exe restart-service），
// 等本进程退出后启动服务。不只依赖服务管理器的失败重启：那需要服务设置了恢复操作，旧版本安装的服务可能没有。
func spawnRestarter() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("安排重新启动失败: %v", err)
		return
	}
	// 运行中的程序已被改名为 meshnet.exe.old，新程序在原来的位置
	bin := filepath.Join(filepath.Dir(exe), "meshnet.exe")
	cmd := exec.Command(bin, "restart-service", "--pid", strconv.Itoa(os.Getpid()))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := cmd.Start(); err != nil {
		log.Printf("安排重新启动失败: %v", err)
		return
	}
	cmd.Process.Release()
}

// cmdRestartService 等待旧的服务进程（--pid）退出，然后启动服务（已经被服务管理器重启时什么也不做）。
func cmdRestartService(args []string) error {
	fs := flag.NewFlagSet("restart-service", flag.ExitOnError)
	pid := fs.Int("pid", 0, "等待退出的旧服务进程")
	fs.Parse(args)
	if f, err := os.OpenFile(serviceLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
		log.SetFlags(log.Ldate | log.Ltime)
		defer f.Close()
	}
	if *pid > 0 {
		if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(*pid)); err == nil {
			windows.WaitForSingleObject(h, 60*1000)
			windows.CloseHandle(h)
		}
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st, err := s.Query()
		if err == nil {
			switch st.State {
			case svc.Running, svc.StartPending:
				log.Printf("服务已重新启动")
				return nil
			case svc.Stopped:
				err = s.Start()
				if err == nil || errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
					log.Printf("已重新启动服务")
					return nil
				}
				log.Printf("重新启动服务失败，稍后重试: %v", err)
			}
		}
		time.Sleep(time.Second)
	}
	log.Printf("重新启动服务超时")
	return errors.New("重新启动服务超时")
}

// configureService 设置服务的恢复操作和访问权限（安装服务时、服务每次启动时调用）。
func configureService(s *mgr.Service) error {
	// 意外退出、或以非 0 退出码停止（自动更新后）时，5 秒后自动重启
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 24*3600); err != nil {
		return fmt.Errorf("设置恢复操作: %w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("设置恢复操作: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString(serviceSDDL)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(s.Handle, windows.SE_SERVICE, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("设置访问权限: %w", err)
	}
	return nil
}

func configureInstalledService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	return configureService(s)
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

func installService(exe string) (err error) {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	// 已安装：先停止，才能覆盖程序文件。之后任何一步失败都把原来的服务重新启动，
	// 不能让服务停在那里（远程操作时本机会因此失联）
	existing, err := m.OpenService(serviceName)
	if err == nil {
		defer existing.Close()
		stopService(existing)
		defer func() {
			if err != nil {
				if serr := existing.Start(); serr == nil {
					fmt.Println("已重新启动原来的后台服务")
				}
			}
		}()
	}

	dir := installDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	bin := filepath.Join(dir, "meshnet.exe")
	srcDir := filepath.Dir(exe)
	if !samePath(srcDir, dir) {
		// 先写临时文件再替换：中途失败时原来的程序仍然完整，上面重新启动原服务才有意义
		if err := update.ReplaceFile(exe, bin); err != nil {
			return fmt.Errorf("复制 meshnet.exe: %w", err)
		}
		if err := update.ReplaceFile(filepath.Join(srcDir, "wintun.dll"), filepath.Join(dir, "wintun.dll")); err != nil {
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
	if existing == nil {
		defer s.Close()
	}
	if err := configureService(s); err != nil {
		fmt.Printf("警告：%v\n", err)
	}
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
