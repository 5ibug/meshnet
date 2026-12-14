package client

import (
	"net/netip"
	"sync/atomic"

	"golang.zx2c4.com/wireguard/tun"
)

// loopbackTUN 处理"本机访问自己的虚拟 IP"。
//
// macOS 的 utun 是点对点接口，系统会把发往本机虚拟 IP 的包也送进虚拟网卡，
// 而 WireGuard 中没有指向自己的对端，包会被丢弃，导致本机无法访问自己的虚拟 IP。
// 这里在 WireGuard 读取网卡之前拦截这些包，原样写回网卡作为入站包，由系统协议栈接收。
// 在 Linux / Windows 上系统本身会走回环，这些包不会进入虚拟网卡，包装层没有副作用。
//
// 同时截获发给 MagicDNS 地址的 DNS 查询，在本机应答。
type loopbackTUN struct {
	tun.Device
	self   netip.Addr
	dns    *magicDNS
	offset atomic.Int64 // Read 使用的缓冲区偏移（后台写回 DNS 应答时用同样的偏移）
}

func wrapLoopback(dev tun.Device, self netip.Addr, dns *magicDNS) tun.Device {
	t := &loopbackTUN{Device: dev, self: self, dns: dns}
	if dns != nil {
		dns.send = t.inject
	}
	return t
}

// inject 把一个 IP 包作为入站包写回网卡。
func (t *loopbackTUN) inject(pkt []byte) {
	off := int(t.offset.Load())
	b := make([]byte, off+len(pkt))
	copy(b[off:], pkt)
	t.Device.Write([][]byte{b}, off)
}

func (t *loopbackTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	t.offset.Store(int64(offset))
	for {
		n, err := t.Device.Read(bufs, sizes, offset)
		if n == 0 || err != nil {
			return n, err
		}
		out := 0
		for i := 0; i < n; i++ {
			if isToSelf(bufs[i][offset:offset+sizes[i]], t.self) {
				t.Device.Write([][]byte{bufs[i][:offset+sizes[i]]}, offset)
				continue
			}
			if t.dns != nil {
				if resp := t.dns.handlePacket(bufs[i][offset : offset+sizes[i]]); resp != nil {
					if len(resp) > 0 {
						t.inject(resp)
					}
					continue
				}
			}
			// wireguard-go 按下标把缓冲区和内部元素对应起来，只能拷贝数据，不能交换缓冲区
			if out != i {
				copy(bufs[out][offset:], bufs[i][offset:offset+sizes[i]])
				sizes[out] = sizes[i]
			}
			out++
		}
		if out > 0 {
			return out, nil
		}
	}
}

// isToSelf 判断 IP 包的目标地址是否为本机虚拟 IP。
func isToSelf(pkt []byte, self netip.Addr) bool {
	if len(pkt) < 1 {
		return false
	}
	switch pkt[0] >> 4 {
	case 4:
		if len(pkt) < 20 || !self.Is4() {
			return false
		}
		dst := netip.AddrFrom4([4]byte(pkt[16:20]))
		return dst == self
	case 6:
		if len(pkt) < 40 || !self.Is6() {
			return false
		}
		dst := netip.AddrFrom16([16]byte(pkt[24:40]))
		return dst == self
	}
	return false
}
