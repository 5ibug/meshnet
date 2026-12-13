package main

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
	"unicode/utf16"
)

// readDSStore 按 Finder 的格式读回记录（与写入代码独立实现，用来核对结构）。
func readDSStore(t *testing.T, b []byte) []dsRecord {
	t.Helper()
	u32 := func(off uint32) uint32 { return binary.BigEndian.Uint32(b[4+off:]) }
	if !bytes.Equal(b[:8], []byte{0, 0, 0, 1, 'B', 'u', 'd', '1'}) {
		t.Fatalf("文件头 %x", b[:8])
	}
	rootOff := binary.BigEndian.Uint32(b[8:])
	rootSize := binary.BigEndian.Uint32(b[12:])
	if binary.BigEndian.Uint32(b[16:]) != rootOff {
		t.Fatal("两个根块地址不一致")
	}
	if int(rootOff+rootSize)+4 > len(b) {
		t.Fatal("根块超出文件")
	}
	nBlocks := u32(rootOff)
	var offsets []uint32
	for i := uint32(0); i < nBlocks; i++ {
		offsets = append(offsets, u32(rootOff+8+4*i))
	}
	p := rootOff + 8 + 4*((nBlocks+255)&^255)
	nToc := u32(p)
	p += 4
	toc := map[string]uint32{}
	for i := uint32(0); i < nToc; i++ {
		l := uint32(b[4+p])
		name := string(b[4+p+1 : 4+p+1+l])
		toc[name] = u32(p + 1 + l)
		p += 1 + l + 4
	}
	// 空闲块与已用块不能重叠
	type span struct{ a, z uint32 }
	used := []span{{0, 32}}
	for _, o := range offsets {
		used = append(used, span{o &^ 0x1f, o&^0x1f + 1<<(o&0x1f)})
	}
	for w := 0; w < 32; w++ {
		n := u32(p)
		p += 4
		for i := uint32(0); i < n; i++ {
			a := u32(p)
			p += 4
			if a%(1<<w) != 0 {
				t.Fatalf("空闲块 %#x 没有按 2^%d 对齐", a, w)
			}
			for _, s := range used {
				if a < s.z && s.a < a+1<<w {
					t.Fatalf("空闲块 %#x/2^%d 与已用块 %#x-%#x 重叠", a, w, s.a, s.z)
				}
			}
		}
	}
	if p > rootOff+rootSize {
		t.Fatal("根块内容超出块大小")
	}
	block := func(i uint32) uint32 { return offsets[i] &^ 0x1f }
	dsdb := block(toc["DSDB"])
	rootNode, levels, nrec, nodes, page := u32(dsdb), u32(dsdb+4), u32(dsdb+8), u32(dsdb+12), u32(dsdb+16)
	if levels != 0 || nodes != 1 || page != 0x1000 {
		t.Fatalf("DSDB = levels %d nodes %d page %#x", levels, nodes, page)
	}
	q := block(rootNode)
	if u32(q) != 0 {
		t.Fatal("根节点不是叶子")
	}
	if u32(q+4) != nrec {
		t.Fatalf("记录数 %d ≠ %d", u32(q+4), nrec)
	}
	q += 8
	var recs []dsRecord
	for i := uint32(0); i < nrec; i++ {
		n := u32(q)
		q += 4
		u := make([]uint16, n)
		for j := range u {
			u[j] = binary.BigEndian.Uint16(b[4+q+uint32(2*j):])
		}
		q += 2 * n
		r := dsRecord{name: string(utf16.Decode(u)), code: string(b[4+q : 4+q+4]), typ: string(b[4+q+4 : 4+q+8])}
		q += 8
		switch r.typ {
		case "blob":
			l := u32(q)
			r.data = b[4+q+4 : 4+q+4+l]
			q += 4 + l
		case "long", "type":
			r.data = b[4+q : 4+q+4]
			q += 4
		default:
			t.Fatalf("未知类型 %q", r.typ)
		}
		recs = append(recs, r)
	}
	return recs
}

func TestDSStore(t *testing.T) {
	big := bytes.Repeat([]byte{7}, 5000) // 超过一页：叶子块要变大
	in := []dsRecord{
		ilocRecord("MeshNet.app", 160, 190),
		blobRecord(".", "icvp", []byte("bplist00")),
		ilocRecord("Applications", 480, 190),
		typeRecord(".", "vstl", "icnv"),
		longRecord(".", "vSrn", 1),
		blobRecord(".", "bwsp", []byte("x")),
		blobRecord(".", "pBBk", big),
	}
	b, err := buildDSStore(in)
	if err != nil {
		t.Fatal(err)
	}
	got := readDSStore(t, b)
	want := []string{".bwsp", ".icvp", ".pBBk", ".vSrn", ".vstl", "ApplicationsIloc", "MeshNet.appIloc"}
	if len(got) != len(want) {
		t.Fatalf("读回 %d 条记录", len(got))
	}
	for i, r := range got {
		if r.name+r.code != want[i] {
			t.Errorf("第 %d 条 = %s%s，想要 %s", i, r.name, r.code, want[i])
		}
	}
	if !bytes.Equal(got[2].data, big) {
		t.Error("pBBk 内容不对")
	}
	il := got[6].data
	if binary.BigEndian.Uint32(il) != 160 || binary.BigEndian.Uint32(il[4:]) != 190 || len(il) != 16 {
		t.Errorf("Iloc = %x", il)
	}

	small, err := buildDSStore(in[:6])
	if err != nil {
		t.Fatal(err)
	}
	readDSStore(t, small)
	if len(small) != 4+8192 {
		t.Errorf("小文件长度 %d", len(small))
	}
}

func TestAlias(t *testing.T) {
	created := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	a, err := aliasInfo{
		volName: "MeshNet", volCreated: created, mountPoint: "/Volumes/MeshNet",
		relPath: "/.background/background.tiff", parentCNID: 18, fileCNID: 19, created: created,
	}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if int(binary.BigEndian.Uint16(a[4:])) != len(a) || binary.BigEndian.Uint16(a[6:]) != 2 {
		t.Fatalf("长度/版本 = %x", a[4:8])
	}
	if a[10] != 7 || string(a[11:18]) != "MeshNet" {
		t.Errorf("卷名 %q", a[10:18])
	}
	if string(a[42:44]) != "H+" || binary.BigEndian.Uint32(a[46:]) != 18 || binary.BigEndian.Uint32(a[114:]) != 19 {
		t.Error("文件系统 / CNID 不对")
	}
	if a[50] != 15 || string(a[51:66]) != "background.tiff" {
		t.Errorf("文件名 %q", a[50:66])
	}
	if got := binary.BigEndian.Uint32(a[38:]); got != macTime(created) || got != 3_879_986_400 {
		t.Errorf("卷创建时间 %d", got)
	}
	// 逐个读出扩展字段
	tags := map[int16]string{}
	for p := 150; ; {
		tag := int16(binary.BigEndian.Uint16(a[p:]))
		l := int(binary.BigEndian.Uint16(a[p+2:]))
		if tag == -1 {
			if p+4 != len(a) {
				t.Errorf("结束标记后还有 %d 字节", len(a)-p-4)
			}
			break
		}
		tags[tag] = string(a[p+4 : p+4+l])
		p += 4 + l + l%2
	}
	for tag, want := range map[int16]string{
		0: ".background", 2: "MeshNet:.background:background.tiff",
		18: "/.background/background.tiff", 19: "/Volumes/MeshNet",
	} {
		if tags[tag] != want {
			t.Errorf("字段 %d = %q，想要 %q", tag, tags[tag], want)
		}
	}
}

func TestXMLPlist(t *testing.T) {
	b, err := xmlPlist(map[string]any{"b": true, "i": 2, "f": 1.5, "s": "a<b", "d": []byte{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<key>b</key>\n\t<true/>", "<integer>2</integer>", "<real>1.5</real>", "<string>a&lt;b</string>", "<data>AQI=</data>"} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("缺少 %s：\n%s", want, b)
		}
	}
}
