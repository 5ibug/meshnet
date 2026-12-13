//go:build !darwin

package main

import (
	"errors"
	"time"
)

// 只有 macOS 能生成 DMG；其他系统上只为了能编译和测试。
func statInfo(string) (uint32, time.Time, error) {
	return 0, time.Time{}, errors.New("只能在 macOS 上生成 DMG")
}
