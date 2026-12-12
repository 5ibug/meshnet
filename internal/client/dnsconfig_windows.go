package client

import (
	"fmt"
	"net/netip"
	"os/exec"
)

const nrptComment = "MeshNet MagicDNS"

func powershell(script string) ([]byte, error) {
	return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
}

func removeNRPT() {
	powershell(fmt.Sprintf("Get-DnsClientNrptRule | Where-Object Comment -eq '%s' | Remove-DnsClientNrptRule -Force; Clear-DnsClientCache", nrptComment))
}

// configureDNS 添加名称解析策略（NRPT）规则：.mesh 域名的查询发给 MagicDNS。
func configureDNS(_ string, ip netip.Addr, suffix string) (func(), error) {
	removeNRPT() // 清理上次异常退出时留下的规则
	out, err := powershell(fmt.Sprintf("Add-DnsClientNrptRule -Namespace '.%s' -NameServers '%v' -Comment '%s'; Clear-DnsClientCache", suffix, ip, nrptComment))
	if err != nil {
		return nil, fmt.Errorf("添加 NRPT 规则失败: %v: %s", err, out)
	}
	return removeNRPT, nil
}
