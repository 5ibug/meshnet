//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "meshnet-setup 是 Windows 安装程序，只能在 Windows 上运行。")
	os.Exit(1)
}
