package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 自动安装：下载本平台的安装包，校验大小和 SHA-256，解压后用其中的程序替换本机的程序。
// 替换后由调用者重启（系统服务退出后由服务管理器拉起，窗口程序重新打开自己）。

const (
	maxPackageSize = 512 << 20 // 安装包大小上限
	maxUnpackSize  = 1 << 30   // 解压后的总大小上限
)

// ErrNoPackage 表示这个版本没有本平台的安装包（只能打开下载页手动安装）。
var ErrNoPackage = errors.New("这个版本没有适合本机的安装包")

// Installable 判断 info 是否可以自动安装：有本平台的安装包和校验值。
func Installable(info *Info) bool {
	return info != nil && info.URL != "" && len(info.SHA256) == 64
}

// checkURL 要求安装包地址是 HTTPS，或者与服务器同源（自建服务器可能只用 HTTP）。
func checkURL(server, link string) error {
	u, err := url.Parse(link)
	if err != nil || u.Host == "" {
		return fmt.Errorf("安装包地址无效：%q", link)
	}
	if u.Scheme == "https" {
		return nil
	}
	s, err := url.Parse(server)
	if err == nil && u.Scheme == s.Scheme && strings.EqualFold(u.Host, s.Host) {
		return nil
	}
	return fmt.Errorf("安装包地址不是 HTTPS：%s", link)
}

// Download 把 info 的安装包下载到 dir 中，校验大小和 SHA-256 后返回文件路径。
// server 是检查更新时使用的服务器地址。
func Download(ctx context.Context, server string, info *Info, dir string) (string, error) {
	if !Installable(info) {
		return "", ErrNoPackage
	}
	if err := checkURL(server, info.URL); err != nil {
		return "", err
	}
	want, err := hex.DecodeString(info.SHA256)
	if err != nil {
		return "", fmt.Errorf("校验值无效：%q", info.SHA256)
	}
	name := path.Base(info.FileName)
	if name == "" || name == "." || name == "/" || strings.ContainsAny(name, `\/:`) {
		name = "package"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载安装包失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载安装包失败：服务器返回 %s", resp.Status)
	}
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxPackageSize+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("下载安装包失败：%w", err)
	case n > maxPackageSize:
		return "", errors.New("安装包太大")
	case info.Size > 0 && n != info.Size:
		return "", fmt.Errorf("安装包不完整：%d / %d 字节", n, info.Size)
	case !bytes.Equal(h.Sum(nil), want):
		return "", errors.New("安装包校验失败（SHA-256 不一致），已放弃安装")
	}
	return p, nil
}

// Unpack 把 .zip 或 .tar.gz 安装包解压到 dir。拒绝指向 dir 以外的路径；忽略链接（安装包里没有）。
func Unpack(pkg, dir string) error {
	lower := strings.ToLower(pkg)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return unzip(pkg, dir)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return untar(pkg, dir)
	}
	return fmt.Errorf("不支持的安装包格式：%s", filepath.Base(pkg))
}

// target 返回压缩包内路径 name 在 dir 下的位置；越界或是 macOS 附加信息文件时返回空串。
func target(dir, name string) (string, error) {
	name = strings.TrimPrefix(strings.ReplaceAll(name, `\`, "/"), "./")
	clean := path.Clean("/" + name)[1:]
	if clean == "" {
		return "", nil
	}
	if !fs.ValidPath(clean) || clean != strings.TrimSuffix(name, "/") {
		return "", fmt.Errorf("安装包中的路径无效：%q", name)
	}
	if clean == "__MACOSX" || strings.HasPrefix(clean, "__MACOSX/") || strings.HasPrefix(path.Base(clean), "._") {
		return "", nil
	}
	return filepath.Join(dir, filepath.FromSlash(clean)), nil
}

func writeFile(p string, r io.Reader, mode fs.FileMode, budget *int64) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode&0o755|0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, *budget+1))
	*budget -= n
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && *budget < 0 {
		err = errors.New("安装包解压后太大")
	}
	return err
}

func unzip(pkg, dir string) error {
	zr, err := zip.OpenReader(pkg)
	if err != nil {
		return fmt.Errorf("打开安装包失败：%w", err)
	}
	defer zr.Close()
	budget := int64(maxUnpackSize)
	for _, f := range zr.File {
		p, err := target(dir, f.Name)
		if err != nil {
			return err
		}
		if p == "" {
			continue
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			err = os.MkdirAll(p, 0o755)
		case mode.IsRegular():
			var rc io.ReadCloser
			if rc, err = f.Open(); err == nil {
				err = writeFile(p, rc, mode, &budget)
				rc.Close()
			}
		}
		if err != nil {
			return fmt.Errorf("解压 %s：%w", f.Name, err)
		}
	}
	return nil
}

func untar(pkg, dir string) error {
	f, err := os.Open(pkg)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("打开安装包失败：%w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	budget := int64(maxUnpackSize)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("解压安装包失败：%w", err)
		}
		p, err := target(dir, h.Name)
		if err != nil {
			return err
		}
		if p == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(p, 0o755)
		case tar.TypeReg:
			err = writeFile(p, tr, fs.FileMode(h.Mode), &budget)
		}
		if err != nil {
			return fmt.Errorf("解压 %s：%w", h.Name, err)
		}
	}
}

// Find 在解压目录 dir 中找到名为 name 的普通文件（如 meshnet、meshnet.exe、MeshNet.app 里的 meshnet-gui）。
// 有多个时返回路径最短的。
func Find(dir, name string) (string, error) {
	var found string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && d.Name() == name && (found == "" || len(p) < len(found)) {
			found = p
		}
		return nil
	})
	if err == nil && found == "" {
		err = fmt.Errorf("安装包中没有 %s", name)
	}
	return found, err
}

// FindDir 在解压目录 dir 中找到名为 name 的目录（如 MeshNet.app）。
func FindDir(dir, name string) (string, error) {
	var found string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == name {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	if err == nil && found == "" {
		err = fmt.Errorf("安装包中没有 %s", name)
	}
	return found, err
}

// CheckBinary 运行新程序的 version --short，确认它能在本机运行并且版本号是 want。
func CheckBinary(ctx context.Context, bin, want string) error {
	if runtime.GOOS != "windows" {
		if err := os.Chmod(bin, 0o755); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version", "--short").Output()
	if err != nil {
		return fmt.Errorf("新版本程序无法在本机运行：%w", err)
	}
	if got := strings.TrimSpace(string(out)); Compare(got, want) != 0 {
		return fmt.Errorf("新版本程序的版本号是 %q，应为 %s", got, want)
	}
	return nil
}

// ReplaceFile 用 src 替换 dst：先复制到 dst 旁边的临时文件再改名，替换过程中 dst 始终完整。
// Windows 上运行中的程序和加载中的 DLL 不能覆盖，但可以改名：先把 dst 改名为 dst.old 再放入新文件。
func ReplaceFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := fs.FileMode(0o755)
	if fi, err := os.Stat(dst); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp := dst + ".new"
	os.Remove(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(dst); err == nil {
			old := dst + ".old"
			os.Remove(old) // 上次更新留下的（那时还在运行，删不掉）
			if err := os.Rename(dst, old); err != nil {
				os.Remove(tmp)
				return err
			}
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// CleanupOld 删除上次在 Windows 上替换时留下的 .old 文件（程序重启后才能删除）。
func CleanupOld(files ...string) {
	for _, f := range files {
		os.Remove(f + ".old")
	}
}

// InstallBinary 下载 info 的安装包，用其中的同名程序替换 exe，并替换 exe 旁边已经存在的 extras
// （如 Windows 上的 wintun.dll）。work 是存放下载和解压文件的临时目录的上级目录。
// 替换后需要调用者重启程序才会生效。
func InstallBinary(ctx context.Context, server string, info *Info, work, exe string, extras ...string) error {
	tmp, err := os.MkdirTemp(work, "update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	pkg, err := Download(ctx, server, info, tmp)
	if err != nil {
		return err
	}
	dir := filepath.Join(tmp, "files")
	if err := Unpack(pkg, dir); err != nil {
		return err
	}
	name := "meshnet"
	if runtime.GOOS == "windows" {
		name = "meshnet.exe"
	}
	bin, err := Find(dir, name)
	if err != nil {
		return err
	}
	if err := CheckBinary(ctx, bin, info.Version); err != nil {
		return err
	}
	for _, extra := range extras {
		src, dst := filepath.Join(filepath.Dir(bin), extra), filepath.Join(filepath.Dir(exe), extra)
		if !exists(src) || !exists(dst) || SameContent(src, dst) {
			continue
		}
		if err := ReplaceFile(src, dst); err != nil {
			return fmt.Errorf("替换 %s：%w", extra, err)
		}
	}
	if err := ReplaceFile(bin, exe); err != nil {
		return fmt.Errorf("替换 %s：%w", exe, err)
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// SameContent 判断两个文件内容是否相同（任一读不到时返回 false）。
// 更新时内容没变的文件不必替换：少动正在使用的文件，也不会留下多余的 .old。
func SameContent(a, b string) bool {
	if fa, err := os.Stat(a); err != nil {
		return false
	} else if fb, err := os.Stat(b); err != nil || fa.Size() != fb.Size() {
		return false
	}
	ha, ea := fileHash(a)
	hb, eb := fileHash(b)
	return ea == nil && eb == nil && ha == hb
}

func fileHash(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
