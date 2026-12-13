// mkdmg 生成 macOS 的拖拽安装镜像：打开后左边是 MeshNet.app，右边是“应用程序”文件夹，
// 背景图上有箭头和说明。只能在 macOS 上运行（用到 hdiutil、tiffutil、osascript）。
//
//	go run ./tools/mkdmg -app dist/macos/MeshNet.app -out dist/MeshNet-macos.dmg
package main

import (
	_ "embed"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

//go:embed helper.js
var helperJS []byte

// 窗口内容区大小与图标位置（点，原点在左上），需与 helper.js 一致。
const (
	winW, winH = 640, 400
	appX, appY = 160, 190
	dstX, dstY = 480, 190
	iconSize   = 128
)

var (
	title = "把 MeshNet 拖到“应用程序”文件夹"
	hint1 = "已装有旧版本时选择“替换”；如果 MeshNet 正在运行，请先在菜单栏图标里退出。"
	hint2 = "首次打开如被系统拦截：系统设置 → 隐私与安全性 → 仍要打开。"
)

func main() {
	app := flag.String("app", "", "要放进镜像的 .app")
	out := flag.String("out", "", "输出的 .dmg")
	vol := flag.String("volname", "MeshNet", "卷名")
	flag.Parse()
	if *app == "" || *out == "" {
		flag.Usage()
		os.Exit(2)
	}
	log.SetFlags(0)
	log.SetPrefix("mkdmg: ")
	if err := build(*app, *out, *vol); err != nil {
		log.Fatal(err)
	}
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	b, err := cmd.CombinedOutput()
	if err != nil {
		return string(b), fmt.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, b)
	}
	return string(b), nil
}

func dirSize(dir string) (int64, error) {
	var n int64
	err := filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
		return err
	})
	return n, err
}

var mountRe = regexp.MustCompile(`<key>mount-point</key>\s*<string>([^<]+)</string>`)

func build(app, out, vol string) error {
	appName := filepath.Base(app)
	if filepath.Ext(appName) != ".app" {
		return fmt.Errorf("%s 不是 .app", app)
	}
	size, err := dirSize(app)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "mkdmg-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	// 背景图：1x 与 2x 合成一个 TIFF，Retina 屏上也清晰
	helper := filepath.Join(tmp, "helper.js")
	if err := os.WriteFile(helper, helperJS, 0o644); err != nil {
		return err
	}
	bg1, bg2, bg := filepath.Join(tmp, "bg.png"), filepath.Join(tmp, "bg@2x.png"), filepath.Join(tmp, "background.tiff")
	if _, err := run("/usr/bin/osascript", "-l", "JavaScript", helper, "background", title, hint1, hint2, bg1, bg2); err != nil {
		return err
	}
	if _, err := run("/usr/bin/tiffutil", "-cathidpicheck", bg1, bg2, "-out", bg); err != nil {
		return err
	}

	// 读写镜像（HFS+：Finder 的 Alias 记录依赖 HFS+ 的 CNID）
	rw := filepath.Join(tmp, "rw.dmg")
	mb := size/(1<<20) + size/(1<<20)/5 + 16
	if _, err := run("/usr/bin/hdiutil", "create", "-size", fmt.Sprintf("%dm", mb), "-fs", "HFS+",
		"-volname", vol, "-ov", rw); err != nil {
		return err
	}
	o, err := run("/usr/bin/hdiutil", "attach", "-readwrite", "-noverify", "-noautoopen", "-nobrowse",
		"-mountrandom", tmp, "-plist", rw)
	if err != nil {
		return err
	}
	m := mountRe.FindStringSubmatch(o)
	if m == nil {
		return fmt.Errorf("hdiutil attach 没有返回挂载点：\n%s", o)
	}
	mnt := m[1]
	detached := false
	detach := func() error {
		if detached {
			return nil
		}
		var err error
		for i := 0; i < 5; i++ {
			if _, err = run("/usr/bin/hdiutil", "detach", mnt); err == nil {
				detached = true
				return nil
			}
			time.Sleep(time.Second)
		}
		_, err = run("/usr/bin/hdiutil", "detach", "-force", mnt)
		detached = err == nil
		return err
	}
	defer detach()

	if err := fill(mnt, app, appName, vol, bg, helper); err != nil {
		return err
	}
	if err := detach(); err != nil {
		return err
	}
	os.Remove(out)
	if _, err := run("/usr/bin/hdiutil", "convert", rw, "-format", "UDZO", "-imagekey", "zlib-level=9", "-o", out); err != nil {
		return err
	}
	fmt.Println("已生成", out)
	return nil
}

// fill 往挂载好的读写镜像里放入应用、“应用程序”链接、背景图和 Finder 的窗口设置。
func fill(mnt, app, appName, vol, bg, helper string) error {
	if _, err := run("/usr/bin/ditto", app, filepath.Join(mnt, appName)); err != nil {
		return err
	}
	if err := os.Symlink("/Applications", filepath.Join(mnt, "Applications")); err != nil {
		return err
	}
	bgDir := filepath.Join(mnt, ".background")
	if err := os.Mkdir(bgDir, 0o755); err != nil {
		return err
	}
	if _, err := run("/bin/cp", bg, filepath.Join(bgDir, "background.tiff")); err != nil {
		return err
	}
	run("/usr/bin/chflags", "hidden", bgDir)

	// 卷图标用应用的图标
	if icns, err := filepath.Glob(filepath.Join(app, "Contents", "Resources", "*.icns")); err == nil && len(icns) > 0 {
		if _, err := run("/bin/cp", icns[0], filepath.Join(mnt, ".VolumeIcon.icns")); err == nil {
			// FinderInfo 的 kHasCustomIcon（0x0400）标记
			if _, err := run("/usr/bin/xattr", "-wx", "com.apple.FinderInfo",
				"0000000000000000040000000000000000000000000000000000000000000000", mnt); err != nil {
				log.Printf("设置卷图标失败（忽略）：%v", err)
			}
		}
	}

	rel := ".background/background.tiff"
	alias, err := aliasFor(mnt, vol, rel)
	if err != nil {
		return err
	}
	bmkFile := filepath.Join(filepath.Dir(helper), "bookmark")
	if _, err := run("/usr/bin/osascript", "-l", "JavaScript", helper, "bookmark", filepath.Join(mnt, rel), bmkFile); err != nil {
		return err
	}
	bookmark, err := os.ReadFile(bmkFile)
	if err != nil {
		return err
	}

	bwsp, err := binaryPlist(map[string]any{
		"ContainerShowSidebar": false,
		"ShowPathbar":          false,
		"ShowSidebar":          false,
		"ShowStatusBar":        false,
		"ShowTabView":          false,
		"ShowToolbar":          false,
		"SidebarWidth":         0,
		"WindowBounds":         fmt.Sprintf("{{200, 120}, {%d, %d}}", winW, winH),
	})
	if err != nil {
		return err
	}
	icvp, err := binaryPlist(map[string]any{
		"arrangeBy":            "none",
		"backgroundColorBlue":  1.0,
		"backgroundColorGreen": 1.0,
		"backgroundColorRed":   1.0,
		"backgroundImageAlias": alias,
		"backgroundType":       2,
		"gridOffsetX":          0.0,
		"gridOffsetY":          0.0,
		"gridSpacing":          100.0,
		"iconSize":             float64(iconSize),
		"labelOnBottom":        true,
		"scrollPositionX":      0.0,
		"scrollPositionY":      0.0,
		"showIconPreview":      true,
		"showItemInfo":         false,
		"textSize":             13.0,
		"viewOptionsVersion":   1,
	})
	if err != nil {
		return err
	}
	ds, err := buildDSStore([]dsRecord{
		blobRecord(".", "bwsp", bwsp),
		blobRecord(".", "icvp", icvp),
		blobRecord(".", "pBBk", bookmark),
		longRecord(".", "vSrn", 1),
		typeRecord(".", "vstl", "icnv"),
		ilocRecord(appName, appX, appY),
		ilocRecord("Applications", dstX, dstY),
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(mnt, ".DS_Store"), ds, 0o644); err != nil {
		return err
	}
	os.RemoveAll(filepath.Join(mnt, ".fseventsd"))
	return nil
}
