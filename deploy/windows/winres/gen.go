//go:build ignore

// gen 生成 Windows 程序图标资源（.syso），Go 编译时会自动链接同一目录下的 .syso 文件。
// 图标 PNG 由 cmd/meshnet-gui 的 appIcon 绘制；修改图标后在仓库根目录运行：
//
//	WIN_ICON_OUT="$PWD/deploy/windows/winres" go test -count=1 -run TestWindowsIcons ./cmd/meshnet-gui
//	go run deploy/windows/winres/gen.go
//
// 输出 cmd/meshnet-gui、cmd/meshnet 和 cmd/meshnet-setup 下的 rsrc_windows_{amd64,arm64}.syso。
// 只用标准库：写一个只含 .rsrc 节的 COFF 目标文件（RT_ICON + RT_GROUP_ICON，图标数据是 PNG，Vista 起支持）。
// 安装程序另带清单（RT_MANIFEST）：声明以普通权限运行，否则 Windows 看到文件名里的 Setup
// 会自动要求管理员权限，安装到管理员账号的目录里。
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/png"
	"log"
	"os"
	"path/filepath"
)

var sizes = []int{256, 64, 48, 40, 32, 24, 20, 16}

const (
	rtIcon      = 3
	rtGroupIcon = 14
	rtManifest  = 24
	langEnUS    = 0x0409
)

var machines = map[string]struct {
	machine uint16
	reloc   uint16 // ADDR32NB：相对映像基址的 32 位地址
}{
	"amd64": {0x8664, 3}, // IMAGE_REL_AMD64_ADDR32NB
	"arm64": {0xAA64, 2}, // IMAGE_REL_ARM64_ADDR32NB
}

func main() {
	dir := filepath.Join("deploy", "windows", "winres")
	var icons [][]byte
	for _, s := range sizes {
		b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("icon%d.png", s)))
		if err != nil {
			log.Fatal(err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(b))
		if err != nil || cfg.Width != s || cfg.Height != s {
			log.Fatalf("icon%d.png 尺寸不对: %v", s, err)
		}
		icons = append(icons, b)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "setup.manifest"))
	if err != nil {
		log.Fatal(err)
	}
	for _, cmd := range []string{"meshnet-gui", "meshnet", "meshnet-setup"} {
		var m []byte
		if cmd == "meshnet-setup" {
			m = manifest
		}
		data, relocs := resources(icons, m)
		for arch, mc := range machines {
			out := filepath.Join("cmd", cmd, "rsrc_windows_"+arch+".syso")
			if err := os.WriteFile(out, coff(mc.machine, mc.reloc, data, relocs), 0o644); err != nil {
				log.Fatal(err)
			}
			fmt.Println("已生成", out)
		}
	}
}

// resources 生成资源目录树和数据，返回 .rsrc 节内容和需要重定位的位置（数据项的 OffsetToData）。
//
// 布局：类型目录 → 名称目录 → 语言目录 → 数据项，最后是各项数据。目录中的偏移相对 .rsrc 节开头；
// 数据项里的是 RVA，由链接器按重定位填写。
func resources(icons [][]byte, manifest []byte) ([]byte, []uint32) {
	type leaf struct {
		typ, id uint16
		data    []byte
	}
	var leaves []leaf
	for i, b := range icons {
		leaves = append(leaves, leaf{rtIcon, uint16(i + 1), b})
	}
	var grp bytes.Buffer
	w := func(v any) { binary.Write(&grp, binary.LittleEndian, v) }
	w([3]uint16{0, 1, uint16(len(icons))}) // GRPICONDIR：保留、类型 1（图标）、数量
	for i, b := range icons {
		dim := uint8(sizes[i])
		if sizes[i] >= 256 {
			dim = 0 // 0 表示 256
		}
		w([4]uint8{dim, dim, 0, 0})
		w([2]uint16{1, 32}) // 平面数、位深
		w(uint32(len(b)))
		w(uint16(i + 1))
	}
	// 同一组图标放两份：资源管理器用编号最小的；Wails 窗口和任务栏用 IDI_APPLICATION（32512），对话框用 3
	leaves = append(leaves, leaf{rtGroupIcon, 3, grp.Bytes()}, leaf{rtGroupIcon, 32512, grp.Bytes()})

	// 按类型分组（类型 ID 升序：RT_ICON=3 在前）
	types := []uint16{rtIcon, rtGroupIcon}
	if manifest != nil {
		leaves = append(leaves, leaf{rtManifest, 1, manifest}) // CREATEPROCESS_MANIFEST_RESOURCE_ID
		types = append(types, rtManifest)
	}
	byType := map[uint16][]int{}
	for i, l := range leaves {
		byType[l.typ] = append(byType[l.typ], i)
	}

	const dirHdr, dirEnt, dataEnt = 16, 8, 16
	// 先算各部分的大小和位置
	off := dirHdr + dirEnt*len(types) // 类型目录
	nameDir := map[uint16]int{}
	for _, t := range types {
		nameDir[t] = off
		off += dirHdr + dirEnt*len(byType[t])
	}
	langDir := make([]int, len(leaves))
	for i := range leaves {
		langDir[i] = off
		off += dirHdr + dirEnt
	}
	dataEntry := make([]int, len(leaves))
	for i := range leaves {
		dataEntry[i] = off
		off += dataEnt
	}
	dataOff := make([]int, len(leaves))
	for i, l := range leaves {
		off = (off + 7) &^ 7
		dataOff[i] = off
		off += len(l.data)
	}
	buf := make([]byte, (off+7)&^7)
	le := binary.LittleEndian
	dir := func(at, nIDs int) {
		le.PutUint16(buf[at+14:], uint16(nIDs)) // NumberOfIdEntries（前面的特征、时间、版本、命名项数都是 0）
	}
	ent := func(at, i int, id uint32, target int, sub bool) {
		p := at + dirHdr + i*dirEnt
		le.PutUint32(buf[p:], id)
		v := uint32(target)
		if sub {
			v |= 0x80000000
		}
		le.PutUint32(buf[p+4:], v)
	}
	dir(0, len(types))
	for i, t := range types {
		ent(0, i, uint32(t), nameDir[t], true)
		dir(nameDir[t], len(byType[t]))
		for j, li := range byType[t] {
			ent(nameDir[t], j, uint32(leaves[li].id), langDir[li], true)
		}
	}
	var relocs []uint32
	for i, l := range leaves {
		dir(langDir[i], 1)
		ent(langDir[i], 0, langEnUS, dataEntry[i], false)
		le.PutUint32(buf[dataEntry[i]:], uint32(dataOff[i])) // 相对节开头，链接器加上节的 RVA
		le.PutUint32(buf[dataEntry[i]+4:], uint32(len(l.data)))
		relocs = append(relocs, uint32(dataEntry[i]))
		copy(buf[dataOff[i]:], l.data)
	}
	return buf, relocs
}

// coff 把 .rsrc 节包装成 COFF 目标文件：文件头、节头、节数据、重定位表、符号表（节符号）、空字符串表。
func coff(machine, relocType uint16, data []byte, relocs []uint32) []byte {
	const fileHdr, secHdr, relocSize, symSize = 20, 40, 10, 18
	dataAt := fileHdr + secHdr
	relocAt := dataAt + len(data)
	symAt := relocAt + relocSize*len(relocs)

	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	// IMAGE_FILE_HEADER
	w(machine)
	w(uint16(1))     // 节数
	w(uint32(0))     // 时间戳（固定，保证输出可复现）
	w(uint32(symAt)) // 符号表位置
	w(uint32(1))     // 符号数
	w(uint16(0))     // 可选头大小
	w(uint16(0))     // 特征
	// IMAGE_SECTION_HEADER
	b.WriteString(".rsrc\x00\x00\x00")
	w(uint32(0)) // VirtualSize
	w(uint32(0)) // VirtualAddress
	w(uint32(len(data)))
	w(uint32(dataAt))
	w(uint32(relocAt))
	w(uint32(0)) // 行号
	w(uint16(len(relocs)))
	w(uint16(0))
	w(uint32(0x40000040)) // 已初始化数据、可读
	b.Write(data)
	for _, r := range relocs {
		w(r)         // 节内位置
		w(uint32(0)) // 符号 0：.rsrc 节符号
		w(relocType)
	}
	// 符号 0：.rsrc 节
	b.WriteString(".rsrc\x00\x00\x00")
	w(uint32(0)) // 值
	w(int16(1))  // 所在节（从 1 开始）
	w(uint16(0)) // 类型
	w(uint8(3))  // IMAGE_SYM_CLASS_STATIC
	w(uint8(0))  // 辅助符号数
	w(uint32(4)) // 字符串表：只有长度字段
	return b.Bytes()
}
