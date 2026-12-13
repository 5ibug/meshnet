//go:build !darwin

package main

import "github.com/5ibug/meshnet/internal/client"

// syncService 只在 macOS 上自动更新后台服务；其他系统由窗口里的“更新后台服务”按钮处理。
func (g *gui) syncService(*client.Status) {}
