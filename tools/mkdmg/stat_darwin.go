package main

import (
	"syscall"
	"time"
)

// statInfo 取得文件的 CNID（HFS+ 上就是 inode 号）和创建时间。
func statInfo(path string) (cnid uint32, created time.Time, err error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, time.Time{}, err
	}
	return uint32(st.Ino), time.Unix(st.Birthtimespec.Sec, st.Birthtimespec.Nsec), nil
}
