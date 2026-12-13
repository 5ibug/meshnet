package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// pack 按 build.sh 的方式拼接安装程序：本体 + 压缩包 + 结尾标记。
func pack(stub []byte, files map[string]string) []byte {
	var z bytes.Buffer
	w := zip.NewWriter(&z)
	for name, data := range files {
		f, _ := w.Create(name)
		f.Write([]byte(data))
	}
	w.Close()
	out := append(append([]byte{}, stub...), z.Bytes()...)
	return append(out, fmt.Sprintf("%020d%s", z.Len(), trailerMagic)...)
}

func TestPayload(t *testing.T) {
	stub := bytes.Repeat([]byte("MZ-stub-"), 1000)
	exe := pack(stub, map[string]string{
		"meshnet-windows-amd64/meshnet-gui.exe": "gui",
		"meshnet-windows-amd64/meshnet.exe":     "cli",
		"meshnet-windows-amd64/wintun.dll":      "dll",
		"meshnet-windows-amd64/MeshNet.bat":     "bat",
	})
	p, err := openPayload(bytes.NewReader(exe), int64(len(exe)))
	if err != nil {
		t.Fatal(err)
	}
	if p.stubSize != int64(len(stub)) {
		t.Fatalf("本体长度 %d，应为 %d", p.stubSize, len(stub))
	}
	files, err := p.files()
	if err != nil || len(files) != 4 || files["meshnet-gui.exe"] == nil {
		t.Fatalf("文件列表不对: %v %v", files, err)
	}
	dir := t.TempDir()
	if err := extract(files["meshnet.exe"], filepath.Join(dir, "meshnet.exe")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "meshnet.exe")); string(b) != "cli" {
		t.Fatalf("解压内容不对: %q", b)
	}

	// 卸载程序 = 本体，再打开时没有安装包
	un := filepath.Join(dir, "uninstall.exe")
	if err := copyStub(bytes.NewReader(exe), p.stubSize, un); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(un)
	if !bytes.Equal(b, stub) {
		t.Fatal("卸载程序内容不对")
	}
	if _, err := openPayload(bytes.NewReader(b), int64(len(b))); err != errNoPayload {
		t.Fatalf("本体不应带安装包: %v", err)
	}

	// 缺文件、带子目录、标记损坏
	bad := pack(stub, map[string]string{"x/meshnet-gui.exe": "gui"})
	if p, err := openPayload(bytes.NewReader(bad), int64(len(bad))); err != nil {
		t.Fatal(err)
	} else if _, err := p.files(); err == nil {
		t.Fatal("缺少 meshnet.exe 应报错")
	}
	bad = pack(stub, map[string]string{"x/sub/evil.exe": "x", "x/meshnet-gui.exe": "", "x/meshnet.exe": "", "x/wintun.dll": ""})
	if p, _ := openPayload(bytes.NewReader(bad), int64(len(bad))); p != nil {
		if _, err := p.files(); err == nil {
			t.Fatal("子目录中的文件应拒绝")
		}
	}
	broken := append(append([]byte{}, stub...), []byte("99999999999999999999"+trailerMagic)...)
	if _, err := openPayload(bytes.NewReader(broken), int64(len(broken))); err == nil || err == errNoPayload {
		t.Fatalf("损坏的标记应报错: %v", err)
	}
}

func TestAutostart(t *testing.T) {
	newExe := `C:\Users\a\AppData\Local\Programs\MeshNet\meshnet-gui.exe`
	cases := []struct {
		in, out string
		ok      bool
	}{
		{`"C:\Users\a\Desktop\meshnet-windows-amd64\meshnet-gui.exe"`, `"` + newExe + `"`, true},
		{`"D:\tools\MeshNet\MESHNET-GUI.EXE" --hidden`, `"` + newExe + `" --hidden`, true},
		{`C:\old\meshnet-gui.exe --hidden`, `"` + newExe + `" --hidden`, true},
		{`"` + newExe + `"`, "", false},
		{`"C:\Program Files\Other\other.exe" /x`, "", false},
	}
	for _, c := range cases {
		out, ok := rewriteAutostart(c.in, newExe)
		if ok != c.ok || out != c.out {
			t.Errorf("rewriteAutostart(%s) = %q %v，应为 %q %v", c.in, out, ok, c.out, c.ok)
		}
	}
	if exe, rest := splitCommand(`"C:\a b\x.exe" -y "z"`); exe != `C:\a b\x.exe` || rest != `-y "z"` {
		t.Fatalf("splitCommand: %q %q", exe, rest)
	}
	if !inDir(`C:\Users\A\AppData\Local\Programs\MeshNet\meshnet-gui.exe`, `c:\users\a\appdata\local\programs\meshnet\`) ||
		inDir(`C:\Users\A\AppData\Local\Programs\MeshNet2\x.exe`, `C:\Users\A\AppData\Local\Programs\MeshNet`) {
		t.Fatal("inDir 不对")
	}
}
