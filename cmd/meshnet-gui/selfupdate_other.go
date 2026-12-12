//go:build !darwin && !windows

package main

import (
	"context"

	"github.com/5ibug/meshnet/internal/update"
)

func selfUpdate(context.Context, string, *update.Info) (func(show bool) error, error) {
	return nil, errManual("这个系统的窗口程序不支持自动安装")
}

func waitPID(int) {}

func cleanupOld() {}
