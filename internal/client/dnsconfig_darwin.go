package client

import (
	"fmt"
	"net/netip"
	"os"
)

// configureDNS 让系统把 .mesh 域名的查询发给 MagicDNS：写入 /etc/resolver/<后缀>。
func configureDNS(_ string, ip netip.Addr, suffix string) (func(), error) {
	path := "/etc/resolver/" + suffix
	if err := os.MkdirAll("/etc/resolver", 0o755); err != nil {
		return nil, err
	}
	content := fmt.Sprintf("# MeshNet MagicDNS（客户端退出时自动删除）\nnameserver %v\n", ip)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return nil, err
	}
	return func() { os.Remove(path) }, nil
}
