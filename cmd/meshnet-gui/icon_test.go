package main

import (
	"bytes"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// 用 WIN_ICON_OUT 指定目录，生成 Windows 资源脚本所需的全部尺寸。
func TestWindowsIcons(t *testing.T) {
	dir := os.Getenv("WIN_ICON_OUT")
	for _, size := range []int{16, 20, 24, 32, 40, 48, 64, 256} {
		b := appIcon(size)
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil || img.Bounds().Dx() != size || img.Bounds().Dy() != size {
			t.Fatalf("invalid %dpx icon: %v", size, err)
		}
		if dir != "" {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon%d.png", size)), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestIcons(t *testing.T) {
	icons := map[string][]byte{
		"template-on.png":  templateIcon(true),
		"template-off.png": templateIcon(false),
		"tray-on.png":      colorIcon("on"),
		"tray-wait.png":    colorIcon("wait"),
		"tray-off.png":     colorIcon("off"),
		"app.png":          appIcon(128),
	}
	dir := os.Getenv("ICON_OUT")
	for name, b := range icons {
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if w := img.Bounds().Dx(); w < 32 {
			t.Fatalf("%s: width %d", name, w)
		}
		if dir != "" {
			os.WriteFile(filepath.Join(dir, name), b, 0o644)
		}
	}
}
