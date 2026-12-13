package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

// Finder 的背景图片要用经典 Alias 记录（版本 2）指向镜像里的文件。
// 记录在挂载好的 HFS+ 读写镜像上生成：CNID、创建时间等在转换成只读镜像后保持不变。

// macEpoch 是 HFS 时间的起点（1904-01-01 UTC）。
var macEpoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)

func macTime(t time.Time) uint32 { return uint32(t.Sub(macEpoch) / time.Second) }

type aliasInfo struct {
	volName    string    // 卷名
	volCreated time.Time // 卷根目录的创建时间
	mountPoint string    // 用户挂载时的位置，如 /Volumes/MeshNet
	relPath    string    // 文件相对卷根的路径，如 /.background/background.tiff
	parentCNID uint32
	fileCNID   uint32
	created    time.Time
}

// pascal 写一个定长 Pascal 字符串（首字节长度，剩余补 0）。
func pascal(w *bytes.Buffer, s string, size int) error {
	if len(s) > size-1 {
		return fmt.Errorf("alias: %q 超过 %d 字节", s, size-1)
	}
	b := make([]byte, size)
	b[0] = byte(len(s))
	copy(b[1:], s)
	w.Write(b)
	return nil
}

func utf16Field(s string) []byte {
	u := utf16.Encode([]rune(s))
	var b bytes.Buffer
	binary.Write(&b, binary.BigEndian, uint16(len(u)))
	binary.Write(&b, binary.BigEndian, u)
	return b.Bytes()
}

func (a aliasInfo) encode() ([]byte, error) {
	rel := strings.TrimPrefix(a.relPath, "/")
	parts := strings.Split(rel, "/")
	file := parts[len(parts)-1]
	parent := ""
	if len(parts) > 1 {
		parent = parts[len(parts)-2]
	}
	carbon := func(s string) string { return strings.ReplaceAll(s, ":", "/") }

	var b bytes.Buffer
	b.Write([]byte{0, 0, 0, 0})                   // 应用信息
	binary.Write(&b, binary.BigEndian, uint16(0)) // 记录长度，最后回填
	binary.Write(&b, binary.BigEndian, uint16(2)) // 版本
	binary.Write(&b, binary.BigEndian, uint16(0)) // 0 = 文件
	if err := pascal(&b, carbon(a.volName), 28); err != nil {
		return nil, err
	}
	binary.Write(&b, binary.BigEndian, macTime(a.volCreated))
	b.WriteString("H+")                           // 文件系统
	binary.Write(&b, binary.BigEndian, uint16(5)) // 可移除磁盘
	binary.Write(&b, binary.BigEndian, a.parentCNID)
	if err := pascal(&b, carbon(file), 64); err != nil {
		return nil, err
	}
	binary.Write(&b, binary.BigEndian, a.fileCNID)
	binary.Write(&b, binary.BigEndian, macTime(a.created))
	b.Write(make([]byte, 8))                      // 类型、创建者
	binary.Write(&b, binary.BigEndian, int16(-1)) // nlvlFrom
	binary.Write(&b, binary.BigEndian, int16(-1)) // nlvlTo
	binary.Write(&b, binary.BigEndian, uint32(0)) // 卷属性
	binary.Write(&b, binary.BigEndian, uint16(0)) // 文件系统 ID
	b.Write(make([]byte, 10))                     // 保留
	if b.Len() != 150 {
		return nil, fmt.Errorf("alias: 固定部分长度 %d", b.Len())
	}

	tag := func(t int16, data []byte) {
		binary.Write(&b, binary.BigEndian, t)
		binary.Write(&b, binary.BigEndian, uint16(len(data)))
		b.Write(data)
		if len(data)%2 == 1 {
			b.WriteByte(0)
		}
	}
	if parent != "" {
		tag(0, []byte(carbon(parent)))
		tag(1, binary.BigEndian.AppendUint32(nil, a.parentCNID))
	}
	tag(2, []byte(carbon(a.volName)+":"+strings.Join(mapStrings(parts, carbon), ":")))
	tag(14, utf16Field(file))
	tag(15, utf16Field(a.volName))
	tag(18, []byte("/"+rel))
	tag(19, []byte(a.mountPoint))
	tag(-1, nil)

	out := b.Bytes()
	binary.BigEndian.PutUint16(out[4:], uint16(len(out)))
	return out, nil
}

func mapStrings(in []string, f func(string) string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = f(s)
	}
	return out
}

// aliasFor 为挂载在 mnt 的卷上的文件 rel 生成 Alias 记录。
func aliasFor(mnt, volName, rel string) ([]byte, error) {
	_, volCreated, err := statInfo(mnt)
	if err != nil {
		return nil, err
	}
	full := filepath.Join(mnt, rel)
	parentCNID, _, err := statInfo(filepath.Dir(full))
	if err != nil {
		return nil, err
	}
	fileCNID, created, err := statInfo(full)
	if err != nil {
		return nil, err
	}
	return aliasInfo{
		volName:    volName,
		volCreated: volCreated,
		mountPoint: "/Volumes/" + volName,
		relPath:    "/" + strings.TrimPrefix(rel, "/"),
		parentCNID: parentCNID,
		fileCNID:   fileCNID,
		created:    created,
	}.encode()
}
