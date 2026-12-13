package main

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
)

// xmlPlist 把简单的字典写成 XML plist（值可以是 bool、int、float64、string、[]byte）。
func xmlPlist(d map[string]any) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	esc := func(s string) string {
		var e bytes.Buffer
		xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "\t<key>%s</key>\n\t", esc(k))
		switch v := d[k].(type) {
		case bool:
			if v {
				b.WriteString("<true/>")
			} else {
				b.WriteString("<false/>")
			}
		case int:
			fmt.Fprintf(&b, "<integer>%d</integer>", v)
		case float64:
			fmt.Fprintf(&b, "<real>%s</real>", strconv.FormatFloat(v, 'f', -1, 64))
		case string:
			fmt.Fprintf(&b, "<string>%s</string>", esc(v))
		case []byte:
			fmt.Fprintf(&b, "<data>%s</data>", base64.StdEncoding.EncodeToString(v))
		default:
			return nil, fmt.Errorf("plist: 不支持 %s 的类型 %T", k, v)
		}
		b.WriteString("\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

// binaryPlist 用系统的 plutil 转成二进制 plist（Finder 在 .DS_Store 里用的格式）。
func binaryPlist(d map[string]any) ([]byte, error) {
	x, err := xmlPlist(d)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/usr/bin/plutil", "-convert", "binary1", "-o", "-", "-")
	cmd.Stdin = bytes.NewReader(x)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("plutil: %v %s", err, errb.String())
	}
	return out.Bytes(), nil
}
