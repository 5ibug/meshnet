//go:build windows

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/5ibug/meshnet/internal/update"
)

var version = "dev"

const (
	appName     = "MeshNet"
	title       = "MeshNet 安装程序"
	uninstTitle = "卸载 MeshNet"
	uninstKey   = `Software\Microsoft\Windows\CurrentVersion\Uninstall\MeshNet`
	runKey      = `Software\Microsoft\Windows\CurrentVersion\Run`
	shortcut    = "MeshNet.lnk"
	uninstExe   = "uninstall.exe"
)

func main() {
	silent := false
	uninstallMode := false
	for _, a := range os.Args[1:] {
		switch strings.ToLower(a) {
		case "/s", "-s", "--silent":
			silent = true
		case "--uninstall", "/uninstall":
			uninstallMode = true
		}
	}
	b, err := newWinBackend(uninstallMode)
	if err != nil {
		fail(silent, title, err)
	}
	defer b.close()
	// 静默模式（/S）：退出码 0 成功，1 失败，2 完成但有警告（如后台服务没有安装或移除），供脚本判断
	if silent {
		var res result
		var err error
		if b.mode == "uninstall" {
			res, err = b.uninstall(func(string) {})
			removeDirLater(b.dir)
		} else {
			res, err = b.install(installOptions{Desktop: true}, func(string) {})
		}
		if err != nil {
			log.Fatal(err)
		}
		if len(res.Warnings) > 0 {
			log.Print(strings.Join(res.Warnings, "\n"))
			os.Exit(2)
		}
		return
	}
	if err := runWizard(b); err != nil {
		fail(false, title, err)
	}
}

func fail(silent bool, caption string, err error) {
	log.Print(err)
	if !silent {
		message(caption, err.Error(), mbIconError)
	}
	os.Exit(1)
}

// runWizard 打开安装向导窗口（界面在 web/，接口见 wizard.go）。
func runWizard(b *winBackend) error {
	// 网页控件的数据放到临时目录，退出后删除，不和 MeshNet 窗口程序共用
	data, err := os.MkdirTemp("", "meshnet-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(data)
	var app *application.App
	z := newWizard(b, func() { app.Quit() })
	caption := title
	if b.mode == "uninstall" {
		caption = uninstTitle
	}
	app = application.New(application.Options{
		Name:    "MeshNet Setup",
		Assets:  application.AssetOptions{Handler: z.handler(), DisableLogging: true},
		Windows: application.WindowsOptions{WebviewUserDataPath: data},
	})
	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:                "setup",
		Title:               caption,
		Width:               560,
		Height:              470, // 含标题栏
		DisableResize:       true,
		MaximiseButtonState: application.ButtonHidden,
		InitialPosition:     application.WindowCentered,
		URL:                 "/",
		BackgroundColour:    application.NewRGB(0xFF, 0xFF, 0xFF),
	})
	// 安装进行中不能关闭窗口（半途中断会留下不完整的安装）
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if z.busy() {
			e.Cancel()
		}
	})
	err = app.Run()
	if b.mode == "uninstall" && z.state().Done {
		removeDirLater(b.dir)
	}
	return err
}

// winBackend 是 Windows 上的安装 / 卸载实现。
type winBackend struct {
	mode string
	self string   // 本程序路径
	f    *os.File // 本程序（安装时从末尾读取安装包）
	p    *payload
	dir  string
}

func newWinBackend(uninstallMode bool) (*winBackend, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	b := &winBackend{self: self, mode: "install"}
	f, err := os.Open(self)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	p, err := openPayload(f, fi.Size())
	switch {
	case errors.Is(err, errNoPayload) || uninstallMode:
		// 卸载程序就在安装目录里。卸载会删除整个目录，所以必须确认这确实是 MeshNet 的安装目录：
		// 下载不完整的安装程序（末尾没有安装包）放在“下载”文件夹里运行时，绝不能把“下载”文件夹删掉。
		f.Close()
		dir := filepath.Dir(self)
		if !isInstallDir(dir) {
			if uninstallMode {
				return nil, fmt.Errorf("%s 不是 MeshNet 的安装目录，没有卸载任何东西", dir)
			}
			return nil, errors.New("安装程序不完整（可能下载中断），请重新下载")
		}
		b.mode, b.dir = "uninstall", dir
		return b, nil
	case err != nil:
		f.Close()
		return nil, err
	}
	if _, err := p.files(); err != nil {
		f.Close()
		return nil, err
	}
	b.f, b.p = f, p
	if b.dir, err = installDir(); err != nil {
		f.Close()
		return nil, err
	}
	return b, nil
}

func (b *winBackend) close() {
	if b.f != nil {
		b.f.Close()
	}
}

func (b *winBackend) info() setupInfo {
	return setupInfo{Mode: b.mode, Version: version, Installed: installedVersion(), Dir: b.dir}
}

func (b *winBackend) launch() { start(filepath.Join(b.dir, "meshnet-gui.exe"), "--show") }

// installDir 是安装位置：%LOCALAPPDATA%\Programs\MeshNet（当前用户可写，窗口程序可以自己更新）。
// isInstallDir 判断 dir 是否是 MeshNet 的安装目录：默认安装位置，或卸载信息里登记的位置。
func isInstallDir(dir string) bool {
	same := func(a string) bool {
		return a != "" && strings.EqualFold(filepath.Clean(a), filepath.Clean(dir))
	}
	if d, err := installDir(); err == nil && same(d) {
		return true
	}
	if k, err := registry.OpenKey(registry.CURRENT_USER, uninstKey, registry.QUERY_VALUE); err == nil {
		defer k.Close()
		if loc, _, err := k.GetStringValue("InstallLocation"); err == nil && same(loc) {
			return true
		}
	}
	return false
}

func installDir() (string, error) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", fmt.Errorf("找不到本地应用数据目录: %w", err)
	}
	return filepath.Join(base, "Programs", appName), nil
}

func (b *winBackend) install(opts installOptions, step func(string)) (result, error) {
	var res result
	dir := b.dir
	files, err := b.p.files()
	if err != nil {
		return res, err
	}

	// 关闭正在运行的窗口程序（后台服务不受影响，网络不会断开），记下旧版本所在的文件夹
	step(stepClose)
	for _, exe := range closeGUIs() {
		if d := filepath.Dir(exe); !strings.EqualFold(d, dir) && !containsFold(res.OldDirs, d) {
			res.OldDirs = append(res.OldDirs, d)
		}
	}

	step(stepFiles)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, fmt.Errorf("创建安装目录: %w", err)
	}
	tmp, err := os.MkdirTemp(dir, ".setup-")
	if err != nil {
		return res, fmt.Errorf("写入安装目录: %w", err)
	}
	defer os.RemoveAll(tmp)
	// 先全部解压，再逐个替换；窗口程序最后替换，前面失败时旧版本仍然完整
	names := make([]string, 0, len(files))
	for name, zf := range files {
		if err := extract(zf, filepath.Join(tmp, name)); err != nil {
			return res, fmt.Errorf("解压 %s: %w", name, err)
		}
		if name != "meshnet-gui.exe" {
			names = append(names, name)
		}
	}
	if err := copyStub(b.f, b.p.stubSize, filepath.Join(tmp, uninstExe)); err != nil {
		return res, fmt.Errorf("写入卸载程序: %w", err)
	}
	names = append(names, uninstExe, "meshnet-gui.exe")
	for _, name := range names {
		if err := replaceIfChanged(filepath.Join(tmp, name), filepath.Join(dir, name)); err != nil {
			return res, fmt.Errorf("安装 %s: %w", name, err)
		}
	}
	gui := filepath.Join(dir, "meshnet-gui.exe")

	step(stepShortcut)
	if err := createShortcuts(gui, dir, opts.Desktop); err != nil {
		res.Warnings = append(res.Warnings, "创建快捷方式失败："+err.Error())
	}
	if err := registerUninstall(dir); err != nil {
		res.Warnings = append(res.Warnings, "登记到“应用和功能”失败："+err.Error())
	}
	moveAutostart(gui)

	// 后台服务：meshnet install 会把 meshnet.exe 和 wintun.dll 复制到 Program Files、创建或更新服务并启动
	step(stepService)
	if err := runElevated(filepath.Join(dir, "meshnet.exe"), "install"); err != nil {
		res.Warnings = append(res.Warnings, "后台服务没有安装或更新（"+err.Error()+"）。可以稍后在 MeshNet 窗口里点“安装并启动后台服务”。")
	}
	return res, nil
}

func (b *winBackend) uninstall(step func(string)) (result, error) {
	var res result
	dir := b.dir
	step(stepClose)
	closeGUIs()
	step(stepService)
	if cli := filepath.Join(dir, "meshnet.exe"); exists(cli) {
		if err := runElevated(cli, "uninstall"); err != nil && !errors.Is(err, errExitCode) {
			// 没装服务时 meshnet uninstall 返回非零，不算错误；取消管理员确认时提示
			res.Warnings = append(res.Warnings, "后台服务没有移除（"+err.Error()+"）。可以在管理员命令提示符中运行 meshnet uninstall。")
		}
	}
	step(stepFiles)
	removeShortcuts()
	removeAutostart(dir)
	registry.DeleteKey(registry.CURRENT_USER, uninstKey)
	// 删除程序文件；卸载程序自己正在运行，退出后由 cmd 删除整个目录
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !strings.EqualFold(e.Name(), filepath.Base(b.self)) {
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	return res, nil
}

// replaceIfChanged 用 src 替换 dst；内容相同时跳过（不动正在使用的文件）。
func replaceIfChanged(src, dst string) error {
	if update.SameContent(src, dst) {
		return nil
	}
	return update.ReplaceFile(src, dst)
}

// installedVersion 返回“应用和功能”里登记的版本。
func installedVersion() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, uninstKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, _ := k.GetStringValue("DisplayVersion")
	return v
}

func registerUninstall(dir string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	uninst := `"` + filepath.Join(dir, uninstExe) + `"`
	var size uint64
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil {
				size += uint64(fi.Size())
			}
		}
	}
	for name, v := range map[string]string{
		"DisplayName":          appName,
		"DisplayVersion":       version,
		"Publisher":            appName,
		"DisplayIcon":          filepath.Join(dir, "meshnet-gui.exe") + ",0",
		"InstallLocation":      dir,
		"UninstallString":      uninst,
		"QuietUninstallString": uninst + " /S",
		"URLInfoAbout":         "https://github.com/5ibug/meshnet",
		"InstallDate":          time.Now().Format("20060102"),
	} {
		if err := k.SetStringValue(name, v); err != nil {
			return err
		}
	}
	k.SetDWordValue("NoModify", 1)
	k.SetDWordValue("NoRepair", 1)
	k.SetDWordValue("EstimatedSize", uint32(size/1024))
	return nil
}

// moveAutostart 把指向旧位置窗口程序的开机启动项改到新位置（“登录系统时启动”设置保持不变）。
func moveAutostart(gui string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	names, _ := k.ReadValueNames(-1)
	for _, n := range names {
		v, _, err := k.GetStringValue(n)
		if err != nil {
			continue
		}
		if nv, ok := rewriteAutostart(v, gui); ok {
			k.SetStringValue(n, nv)
		}
	}
}

// removeAutostart 删除指向安装目录中程序的开机启动项。
func removeAutostart(dir string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	names, _ := k.ReadValueNames(-1)
	for _, n := range names {
		v, _, err := k.GetStringValue(n)
		if err != nil {
			continue
		}
		if exe, _ := splitCommand(v); inDir(exe, dir) {
			k.DeleteValue(n)
		}
	}
}

// shortcutPaths 返回开始菜单和（desktop 为真时）桌面上的快捷方式路径。
func shortcutPaths(desktop bool) []string {
	ids := []*windows.KNOWNFOLDERID{windows.FOLDERID_Programs}
	if desktop {
		ids = append(ids, windows.FOLDERID_Desktop)
	}
	var out []string
	for _, id := range ids {
		if d, err := windows.KnownFolderPath(id, 0); err == nil {
			out = append(out, filepath.Join(d, shortcut))
		}
	}
	return out
}

// createShortcuts 在开始菜单（和桌面）创建指向窗口程序的快捷方式（用系统自带的 PowerShell 调 WScript.Shell）。
func createShortcuts(gui, dir string, desktop bool) error {
	const script = `$ErrorActionPreference='Stop'; $w=New-Object -ComObject WScript.Shell; ` +
		`foreach($p in $env:MN_LINKS.Split('|')){ $s=$w.CreateShortcut($p); $s.TargetPath=$env:MN_TARGET; ` +
		`$s.WorkingDirectory=$env:MN_DIR; $s.IconLocation=$env:MN_TARGET+',0'; $s.Description='MeshNet'; $s.Save() }`
	links := shortcutPaths(desktop)
	if len(links) == 0 {
		return errors.New("找不到开始菜单目录")
	}
	cmd := exec.Command(powershell(), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.Env = append(os.Environ(), "MN_LINKS="+strings.Join(links, "|"), "MN_TARGET="+gui, "MN_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func removeShortcuts() {
	for _, p := range shortcutPaths(true) {
		os.Remove(p)
	}
}

func powershell() string {
	p := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if exists(p) {
		return p
	}
	return "powershell.exe"
}

// removeDirLater 在本程序退出后删除 dir（卸载程序不能删除正在运行的自己）。
func removeDirLater(dir string) {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
		CmdLine:       `cmd.exe /c ping -n 3 127.0.0.1 >nul & rmdir /s /q "` + dir + `"`,
	}
	cmd.Dir = os.TempDir()
	cmd.Start()
}

func start(exe string, args ...string) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Start()
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// ---------- Windows 接口 ----------

const (
	createNoWindow    = 0x08000000
	mbOKCancel        = 0x00000001
	mbIconError       = 0x00000010
	mbIconWarning     = 0x00000030
	mbIconInformation = 0x00000040
	mbSetForeground   = 0x00010000
	idOK              = 1
)

func message(caption, text string, flags uint32) int32 {
	r, _ := windows.MessageBox(0, windows.StringToUTF16Ptr(text), windows.StringToUTF16Ptr(caption), flags|mbSetForeground)
	return r
}

// closeGUIs 结束当前用户正在运行的 MeshNet 窗口程序，返回它们的程序路径。
func closeGUIs() []string {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var paths []string
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	self := uint32(os.Getpid())
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == self || !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), "meshnet-gui.exe") {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, e.ProcessID)
		if err != nil {
			continue // 其他用户的进程
		}
		buf := make([]uint16, windows.MAX_LONG_PATH)
		n := uint32(len(buf))
		if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) == nil {
			paths = append(paths, windows.UTF16ToString(buf[:n]))
		}
		if windows.TerminateProcess(h, 0) == nil {
			windows.WaitForSingleObject(h, 5000)
		}
		windows.CloseHandle(h)
	}
	return paths
}

var (
	shell32         = windows.NewLazySystemDLL("shell32.dll")
	shellExecuteExW = shell32.NewProc("ShellExecuteExW")
)

// shellExecuteInfo 对应 SHELLEXECUTEINFOW。
type shellExecuteInfo struct {
	cbSize       uint32
	fMask        uint32
	hwnd         windows.Handle
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     windows.Handle
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    windows.Handle
	dwHotKey     uint32
	hIcon        windows.Handle
	hProcess     windows.Handle
}

var errExitCode = errors.New("命令返回错误")

// runElevated 以管理员身份运行 exe（弹出 UAC 确认）并等待结束。
func runElevated(exe, args string) error {
	const seeMaskNoCloseProcess, seeMaskNoAsync, swHide = 0x40, 0x100, 0
	info := shellExecuteInfo{
		fMask:        seeMaskNoCloseProcess | seeMaskNoAsync,
		lpVerb:       windows.StringToUTF16Ptr("runas"),
		lpFile:       windows.StringToUTF16Ptr(exe),
		lpParameters: windows.StringToUTF16Ptr(args),
		lpDirectory:  windows.StringToUTF16Ptr(filepath.Dir(exe)),
		nShow:        swHide,
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	if r, _, e := shellExecuteExW.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
		if errors.Is(e, windows.ERROR_CANCELLED) {
			return errors.New("取消了管理员确认")
		}
		return fmt.Errorf("无法以管理员身份运行: %v", e)
	}
	if info.hProcess == 0 {
		return nil
	}
	defer windows.CloseHandle(info.hProcess)
	windows.WaitForSingleObject(info.hProcess, 5*60*1000)
	var code uint32
	windows.GetExitCodeProcess(info.hProcess, &code)
	if code != 0 {
		return fmt.Errorf("%w（退出码 %d）", errExitCode, code)
	}
	return nil
}
