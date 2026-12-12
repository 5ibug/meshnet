package main

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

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
