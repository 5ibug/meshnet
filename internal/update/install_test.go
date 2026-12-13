package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct {
	name, body string
	mode       int64
}

func makeTarGz(t *testing.T, files []entry) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(f.name, "/") {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(f.body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func makeZip(t *testing.T, files []entry) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		h.SetMode(os.FileMode(f.mode))
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.body))
	}
	zw.Close()
	return buf.Bytes()
}

func TestUnpackRejectsTraversal(t *testing.T) {
	for _, name := range []string{"../evil", "/etc/evil", "a/../../evil", `..\evil`} {
		dir := t.TempDir()
		pkg := filepath.Join(t.TempDir(), "p.tar.gz")
		os.WriteFile(pkg, makeTarGz(t, []entry{{name: name, body: "x", mode: 0o644}}), 0o600)
		if err := Unpack(pkg, dir); err == nil {
			t.Errorf("tar %q: 应该拒绝", name)
		}
		pkg = filepath.Join(t.TempDir(), "p.zip")
		os.WriteFile(pkg, makeZip(t, []entry{{name: name, body: "x", mode: 0o644}}), 0o600)
		if err := Unpack(pkg, dir); err == nil {
			t.Errorf("zip %q: 应该拒绝", name)
		}
	}
}

func TestUnpackAndFind(t *testing.T) {
	files := []entry{
		{name: "./pkg/", mode: 0o755},
		{name: "pkg/meshnet", body: "bin", mode: 0o755},
		{name: "pkg/sub/meshnet", body: "deeper", mode: 0o755},
		{name: "__MACOSX/pkg/._meshnet", body: "junk", mode: 0o644},
	}
	for _, kind := range []string{"p.tar.gz", "p.zip"} {
		dir := t.TempDir()
		pkg := filepath.Join(t.TempDir(), kind)
		data := makeTarGz(t, files)
		if strings.HasSuffix(kind, ".zip") {
			data = makeZip(t, files)
		}
		os.WriteFile(pkg, data, 0o600)
		if err := Unpack(pkg, dir); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		p, err := Find(dir, "meshnet")
		if err != nil || p != filepath.Join(dir, "pkg", "meshnet") {
			t.Fatalf("%s: Find = %q, %v", kind, p, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "__MACOSX")); err == nil {
			t.Errorf("%s: 不应解压 __MACOSX", kind)
		}
		if runtime.GOOS != "windows" {
			if fi, _ := os.Stat(p); fi.Mode().Perm()&0o100 == 0 {
				t.Errorf("%s: 可执行权限丢失：%v", kind, fi.Mode())
			}
		}
	}
}

// fakeRelease 提供一个安装包：其中的 meshnet 是打印版本号的脚本。
func fakeRelease(t *testing.T, version string) (*httptest.Server, *Info) {
	if runtime.GOOS == "windows" {
		t.Skip("用 shell 脚本模拟新版本程序")
	}
	pkg := makeTarGz(t, []entry{
		{name: "meshnet-linux-amd64/meshnet", body: "#!/bin/sh\necho " + version + "\n", mode: 0o755},
		{name: "meshnet-linux-amd64/meshprobe", body: "probe", mode: 0o755},
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(pkg)
	}))
	t.Cleanup(ts.Close)
	sum := sha256.Sum256(pkg)
	return ts, &Info{
		Version: version, URL: ts.URL + "/download/" + version + "/meshnet-linux-amd64.tar.gz",
		FileName: "meshnet-linux-amd64.tar.gz", Size: int64(len(pkg)), SHA256: hex.EncodeToString(sum[:]),
	}
}

func TestDownloadChecks(t *testing.T) {
	ts, info := fakeRelease(t, "1.2.3")
	ctx := context.Background()

	bad := *info
	bad.SHA256 = strings.Repeat("0", 64)
	if _, err := Download(ctx, ts.URL, &bad, t.TempDir()); err == nil || !strings.Contains(err.Error(), "校验失败") {
		t.Errorf("校验值不对应该失败：%v", err)
	}
	bad = *info
	bad.Size++
	if _, err := Download(ctx, ts.URL, &bad, t.TempDir()); err == nil {
		t.Error("大小不对应该失败")
	}
	// 非 HTTPS 且与服务器不同源
	if _, err := Download(ctx, "https://mesh.example.com", info, t.TempDir()); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Errorf("非 HTTPS 的其他地址应该拒绝：%v", err)
	}
	bad = *info
	bad.SHA256 = ""
	if _, err := Download(ctx, ts.URL, &bad, t.TempDir()); err != ErrNoPackage {
		t.Errorf("没有校验值时应返回 ErrNoPackage：%v", err)
	}
	if p, err := Download(ctx, ts.URL, info, t.TempDir()); err != nil || filepath.Base(p) != info.FileName {
		t.Fatalf("Download = %q, %v", p, err)
	}
}

func TestInstallBinary(t *testing.T) {
	ts, info := fakeRelease(t, "1.2.3")
	dir := t.TempDir()
	exe := filepath.Join(dir, "meshnet")
	os.WriteFile(exe, []byte("old"), 0o755)

	// 安装包里的程序版本号不对：不替换
	wrong := *info
	wrong.Version = "1.2.4"
	if err := InstallBinary(context.Background(), ts.URL, &wrong, t.TempDir(), exe); err == nil {
		t.Fatal("版本号不一致应该失败")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("失败时不应替换程序")
	}

	work := t.TempDir()
	if err := InstallBinary(context.Background(), ts.URL, info, work, exe, "meshprobe"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "echo 1.2.3") {
		t.Fatalf("程序没有替换：%q", b)
	}
	// meshprobe 原来不存在：不应该新增
	if _, err := os.Stat(filepath.Join(dir, "meshprobe")); err == nil {
		t.Error("不应新增原来没有的文件")
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("临时文件没有清理：%v", left)
	}
}

func TestSameContent(t *testing.T) {
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	os.WriteFile(a, []byte("wintun"), 0o644)
	os.WriteFile(b, []byte("wintun"), 0o644)
	os.WriteFile(c, []byte("wintuN"), 0o644)
	if !SameContent(a, b) || SameContent(a, c) || SameContent(a, filepath.Join(dir, "missing")) {
		t.Fatal("SameContent 结果不对")
	}
}
