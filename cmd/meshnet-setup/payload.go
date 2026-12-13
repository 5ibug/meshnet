// meshnet-setup 是 Windows 安装程序：把 MeshNet 装到当前用户的 %LOCALAPPDATA%\Programs\MeshNet，
// 创建桌面和开始菜单快捷方式（指向窗口程序 meshnet-gui.exe），在“应用和功能”里登记卸载，
// 并以管理员身份安装或更新后台服务。
//
// 安装包的结构：安装程序本体 + Windows 压缩包（meshnet-windows-<arch>.zip）+ 36 字节结尾标记
// （20 位十进制的压缩包长度 + "MESHNET-SETUP-V1"），由 build.sh 拼接。
// 安装后本体单独复制为 uninstall.exe；不带压缩包运行时就是卸载程序。
package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
)

const (
	trailerMagic = "MESHNET-SETUP-V1"
	trailerLen   = 20 + len(trailerMagic)
)

// errNoPayload 表示程序末尾没有安装包（即卸载程序）。
var errNoPayload = errors.New("没有安装包")

// payload 是附在安装程序末尾的压缩包。
type payload struct {
	zip      *zip.Reader
	stubSize int64 // 安装程序本体的长度（压缩包之前的部分）
}

// openPayload 读取 f 末尾的安装包。
func openPayload(f io.ReaderAt, size int64) (*payload, error) {
	if size < int64(trailerLen) {
		return nil, errNoPayload
	}
	t := make([]byte, trailerLen)
	if _, err := f.ReadAt(t, size-int64(trailerLen)); err != nil {
		return nil, err
	}
	if string(t[20:]) != trailerMagic {
		return nil, errNoPayload
	}
	n, err := strconv.ParseInt(string(t[:20]), 10, 64)
	if err != nil || n <= 0 || n > size-int64(trailerLen) {
		return nil, errors.New("安装包结尾标记损坏")
	}
	start := size - int64(trailerLen) - n
	zr, err := zip.NewReader(io.NewSectionReader(f, start, n), n)
	if err != nil {
		return nil, fmt.Errorf("安装包损坏: %w", err)
	}
	return &payload{zip: zr, stubSize: start}, nil
}

// files 返回安装包里要安装的文件：压缩包里是 meshnet-windows-<arch>/ 目录下的一层文件，
// 去掉目录名后按文件名返回。拒绝带子目录或不安全的文件名。
func (p *payload) files() (map[string]*zip.File, error) {
	out := map[string]*zip.File{}
	for _, f := range p.zip.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := f.Name
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		}
		if name == "" || strings.ContainsAny(name, `/\:`) || name != path.Base(name) || strings.HasPrefix(name, ".") {
			return nil, fmt.Errorf("安装包里有不支持的文件 %q", f.Name)
		}
		out[name] = f
	}
	for _, need := range []string{"meshnet-gui.exe", "meshnet.exe", "wintun.dll"} {
		if out[need] == nil {
			return nil, fmt.Errorf("安装包里缺少 %s", need)
		}
	}
	return out, nil
}

// extract 把 f 解压到 dst。
func extract(f *zip.File, dst string) error {
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyStub 把安装程序本体（不含安装包）写到 dst，作为卸载程序。
func copyStub(src io.ReaderAt, size int64, dst string) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.NewSectionReader(src, 0, size)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// splitCommand 把 Windows 命令行拆成程序路径和其余参数（程序路径可以带双引号）。
func splitCommand(cmd string) (exe, rest string) {
	cmd = strings.TrimSpace(cmd)
	if strings.HasPrefix(cmd, `"`) {
		if i := strings.IndexByte(cmd[1:], '"'); i >= 0 {
			return cmd[1 : i+1], strings.TrimSpace(cmd[i+2:])
		}
		return strings.Trim(cmd, `"`), ""
	}
	if i := strings.IndexAny(cmd, " \t"); i >= 0 {
		return cmd[:i], strings.TrimSpace(cmd[i+1:])
	}
	return cmd, ""
}

// isGUIExe 判断路径是否是 MeshNet 窗口程序。
func isGUIExe(exe string) bool {
	return strings.EqualFold(winBase(exe), "meshnet-gui.exe")
}

// winBase 返回 Windows 路径的文件名（在任何系统上都按 \ 和 / 分隔）。
func winBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// rewriteAutostart 把指向旧位置窗口程序的开机启动命令改为指向 newExe，保留参数。
// 不是窗口程序的命令，或已经指向 newExe 时返回 false。
func rewriteAutostart(cmd, newExe string) (string, bool) {
	exe, rest := splitCommand(cmd)
	if !isGUIExe(exe) || strings.EqualFold(exe, newExe) {
		return "", false
	}
	out := `"` + newExe + `"`
	if rest != "" {
		out += " " + rest
	}
	return out, true
}

// inDir 判断 Windows 路径 p 是否在目录 dir 中（不区分大小写）。
func inDir(p, dir string) bool {
	p, dir = strings.ToLower(strings.ReplaceAll(p, "/", `\`)), strings.ToLower(strings.ReplaceAll(dir, "/", `\`))
	dir = strings.TrimRight(dir, `\`) + `\`
	return strings.HasPrefix(p, dir)
}
