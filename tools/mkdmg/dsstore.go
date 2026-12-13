package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
)

// Finder 的 .DS_Store 文件：一个 “Bud1” 伙伴分配器里存一棵 B 树（DSDB），
// 每条记录是 (文件名, 四字符代码, 类型, 值)。DMG 里的记录很少，一个叶子节点就够了。
//
// 文件布局（地址都相对于文件第 4 字节）：
//
//	0     36 字节头：1, "Bud1", 根块地址, 根块大小, 根块地址, 16 字节未知
//	根块  块数、偏移表（按 256 项补齐）、目录（"DSDB" → 块号）、32 个空闲链表
//	DSDB  根节点块号、层数、记录数、节点数、页大小
//	叶子  0（叶子标记）、记录数、记录……
//
// 偏移表的每一项是 “块地址 | log2(块大小)”。

type dsRecord struct {
	name string
	code string // 四个字符，如 "Iloc"
	typ  string // "blob" "long" "type" "bool"
	data []byte // blob 的内容、long 的 4 字节、type 的 4 字符、bool 的 1 字节
}

func blobRecord(name, code string, data []byte) dsRecord {
	return dsRecord{name, code, "blob", data}
}

func longRecord(name, code string, v uint32) dsRecord {
	return dsRecord{name, code, "long", binary.BigEndian.AppendUint32(nil, v)}
}

func typeRecord(name, code, v string) dsRecord {
	return dsRecord{name, code, "type", []byte(v)}
}

// ilocRecord 是图标位置（图标中心，窗口内容区坐标，原点在左上）。
func ilocRecord(name string, x, y int) dsRecord {
	b := make([]byte, 16)
	binary.BigEndian.PutUint32(b[0:], uint32(x))
	binary.BigEndian.PutUint32(b[4:], uint32(y))
	binary.BigEndian.PutUint32(b[8:], 0xffffffff)
	binary.BigEndian.PutUint32(b[12:], 0xffff0000)
	return blobRecord(name, "Iloc", b)
}

func (r dsRecord) encode(w *bytes.Buffer) error {
	if len(r.code) != 4 || len(r.typ) != 4 {
		return fmt.Errorf("记录代码 %q / 类型 %q 必须是 4 个字符", r.code, r.typ)
	}
	u := utf16.Encode([]rune(r.name))
	binary.Write(w, binary.BigEndian, uint32(len(u)))
	binary.Write(w, binary.BigEndian, u)
	w.WriteString(r.code)
	w.WriteString(r.typ)
	switch r.typ {
	case "blob":
		binary.Write(w, binary.BigEndian, uint32(len(r.data)))
		w.Write(r.data)
	case "long", "type":
		if len(r.data) != 4 {
			return fmt.Errorf("%s 记录的值必须是 4 字节", r.typ)
		}
		w.Write(r.data)
	case "bool":
		if len(r.data) != 1 {
			return fmt.Errorf("bool 记录的值必须是 1 字节")
		}
		w.Write(r.data)
	default:
		return fmt.Errorf("不支持的记录类型 %q", r.typ)
	}
	return nil
}

// buddy 是一个最简单的伙伴分配器，和 Finder 的格式一致：地址空间 2^31，最小块 32 字节。
type buddy struct{ free [32][]uint32 }

func newBuddy() *buddy {
	b := &buddy{}
	b.free[31] = []uint32{0}
	return b
}

func (b *buddy) alloc(size int) (addr uint32, width int) {
	width = 5
	for 1<<width < size {
		width++
	}
	w := width
	for w < 32 && len(b.free[w]) == 0 {
		w++
	}
	if w == 32 {
		panic("dsstore: 地址空间用完了")
	}
	addr = b.free[w][0]
	b.free[w] = b.free[w][1:]
	for w > width {
		w--
		b.free[w] = append(b.free[w], addr+1<<w)
		sort.Slice(b.free[w], func(i, j int) bool { return b.free[w][i] < b.free[w][j] })
	}
	return addr, width
}

// dsLess 是 Finder 的记录顺序：文件名（不区分大小写），再按代码。
func dsLess(a, b dsRecord) bool {
	la, lb := strings.ToLower(a.name), strings.ToLower(b.name)
	if la != lb {
		return la < lb
	}
	return a.code < b.code
}

// buildDSStore 生成 .DS_Store 文件内容。
func buildDSStore(records []dsRecord) ([]byte, error) {
	recs := append([]dsRecord(nil), records...)
	sort.SliceStable(recs, func(i, j int) bool { return dsLess(recs[i], recs[j]) })

	var leaf bytes.Buffer
	binary.Write(&leaf, binary.BigEndian, uint32(0)) // 0 = 叶子节点
	binary.Write(&leaf, binary.BigEndian, uint32(len(recs)))
	for _, r := range recs {
		if err := r.encode(&leaf); err != nil {
			return nil, err
		}
	}

	const (
		blockRoot = 0
		blockDSDB = 1
		blockLeaf = 2
		nBlocks   = 3
	)
	al := newBuddy()
	al.alloc(32) // 文件头占用地址 0
	rootAddr, rootW := al.alloc(2048)
	dsdbAddr, dsdbW := al.alloc(32)
	leafSize := max(leaf.Len(), 0x1000)
	leafAddr, leafW := al.alloc(leafSize)

	offsets := [nBlocks]uint32{
		blockRoot: rootAddr | uint32(rootW),
		blockDSDB: dsdbAddr | uint32(dsdbW),
		blockLeaf: leafAddr | uint32(leafW),
	}

	var root bytes.Buffer
	binary.Write(&root, binary.BigEndian, uint32(nBlocks))
	binary.Write(&root, binary.BigEndian, uint32(0))
	table := make([]uint32, 256)
	copy(table, offsets[:])
	binary.Write(&root, binary.BigEndian, table)
	binary.Write(&root, binary.BigEndian, uint32(1)) // 目录项数
	root.WriteByte(4)
	root.WriteString("DSDB")
	binary.Write(&root, binary.BigEndian, uint32(blockDSDB))
	for _, list := range al.free {
		binary.Write(&root, binary.BigEndian, uint32(len(list)))
		binary.Write(&root, binary.BigEndian, list)
	}
	if root.Len() > 1<<rootW {
		return nil, fmt.Errorf("dsstore: 根块超出 %d 字节", 1<<rootW)
	}

	var dsdb bytes.Buffer
	for _, v := range []uint32{blockLeaf, 0, uint32(len(recs)), 1, 0x1000} {
		binary.Write(&dsdb, binary.BigEndian, v) // 根节点、层数、记录数、节点数、页大小
	}

	end := uint32(0)
	for _, o := range offsets {
		end = max(end, o&^0x1f+1<<(o&0x1f))
	}
	out := make([]byte, 4+end)
	put := func(addr uint32, b []byte) { copy(out[4+addr:], b) }

	var hdr bytes.Buffer
	binary.Write(&hdr, binary.BigEndian, uint32(1))
	hdr.WriteString("Bud1")
	binary.Write(&hdr, binary.BigEndian, []uint32{rootAddr, 1 << rootW, rootAddr})
	hdr.Write([]byte{0, 0, 0x10, 0x0c, 0, 0, 0, 0x87, 0, 0, 0x20, 0x0b, 0, 0, 0, 0})
	copy(out, hdr.Bytes())

	put(rootAddr, root.Bytes())
	put(dsdbAddr, dsdb.Bytes())
	put(leafAddr, leaf.Bytes())
	return out, nil
}
