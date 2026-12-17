package client

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// 设备唯一标识（machine ID）：同一台机器重装客户端、重新登录也不变，
// 服务器用它记录公告的已读状态（强制公告每台设备只弹一次）和统计设备数。
//
// 来源依次是：宿主提供的标识（Options.MachineID，如手机应用），系统的机器 ID
// （Linux /etc/machine-id、macOS IOPlatformUUID、Windows MachineGuid），
// 都没有时用随机值并保存在状态文件中。原始值不发给服务器，只发送加盐后的 SHA-256。

// hashMachineID 把原始标识转换成发给服务器的形式（64 位十六进制）。
func hashMachineID(raw string) string {
	sum := sha256.Sum256([]byte("meshnet-machine:" + strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// machineID 返回本机的设备标识，必要时生成随机值并写入 st（调用者负责保存）。
func machineID(o *Options, st *State) string {
	if v := strings.TrimSpace(o.MachineID); v != "" {
		return hashMachineID(v)
	}
	if v := strings.TrimSpace(osMachineID()); v != "" {
		return hashMachineID(v)
	}
	if st.MachineID == "" {
		b := make([]byte, 16)
		rand.Read(b)
		st.MachineID = hex.EncodeToString(b)
	}
	return hashMachineID(st.MachineID)
}
