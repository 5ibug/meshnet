package client

import (
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/5ibug/meshnet/internal/protocol"
)

// MagicDNS：同账号的每台设备可以用"设备名.mesh"访问。
//
// 客户端在虚拟网段里占用一个固定地址（网段倒数第二个地址，如 10.88.255.254）作为 DNS 服务器：
// 发往该地址 53 端口的 UDP 包在进入 WireGuard 之前被虚拟网卡包装层截获，直接在本机应答。
// 系统只把 .mesh 域名的查询交给它（macOS /etc/resolver、Linux systemd-resolved、Windows NRPT），
// 其他域名仍走原来的 DNS。
//
// 不能按域名分流的系统（Android）把所有查询都交给它：宿主提供上游 DNS（Options.UpstreamDNS）时，
// 非 .mesh 的查询原样经 UDP 转发给上游，应答再写回虚拟网卡。

// magicDNS 保存"域名 → 虚拟 IP"表并应答查询。
type magicDNS struct {
	ip     netip.Addr // DNS 服务器地址
	suffix string     // "mesh"

	mu    sync.RWMutex
	names map[string]netip.Addr // 小写、ASCII（punycode）形式，不含末尾的点

	// 转发非 .mesh 查询（upstream 为空时返回 REFUSED）
	upstream func() []netip.AddrPort
	protect  func(fd int) error // 转发用的套接字创建后调用（Android：VpnService.protect，让它不走 VPN）
	send     func(pkt []byte)   // 把应答包写回虚拟网卡（由 wrapLoopback 设置）
	inflight chan struct{}      // 限制同时转发的查询数
}

func newMagicDNS(prefix netip.Prefix) *magicDNS {
	return &magicDNS{ip: protocol.MagicDNSIP(prefix), suffix: protocol.MagicDNSSuffix, names: map[string]netip.Addr{},
		inflight: make(chan struct{}, maxDNSForwards)}
}

const (
	maxDNSForwards   = 64 // 同时转发的查询数上限，超出的丢弃（应用会重试）
	maxDNSUpstreams  = 3  // 每次查询最多尝试的上游数
	maxDNSPacketSize = 65535
)

// dnsUpstreamWait 是每个上游的等待时间，超时后换下一个。
var dnsUpstreamWait = 2 * time.Second

// FQDN 返回设备在 MagicDNS 中的域名（见 protocol.FQDN）。
func FQDN(name string) string { return protocol.FQDN(name) }

// update 用网络地图重建域名表。
func (m *magicDNS) update(nm *protocol.NetMap) {
	names := map[string]netip.Addr{}
	add := func(n protocol.Node) {
		if f := FQDN(n.Name); f != "" {
			names[f] = n.IP
		}
	}
	add(nm.Self)
	for _, p := range nm.Peers {
		add(p)
	}
	m.mu.Lock()
	m.names = names
	m.mu.Unlock()
}

func (m *magicDNS) lookup(name string) (netip.Addr, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ip, ok := m.names[name]
	return ip, ok
}

// handlePacket 处理一个从虚拟网卡读到的 IP 包：是发给 MagicDNS 的查询时返回应答包，否则返回 nil。
func (m *magicDNS) handlePacket(pkt []byte) []byte {
	if len(pkt) < 28 || pkt[0]>>4 != 4 || pkt[9] != 17 {
		return nil
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl+8 || netip.AddrFrom4([4]byte(pkt[16:20])) != m.ip {
		return nil
	}
	udp := pkt[ihl:]
	if binary.BigEndian.Uint16(udp[2:4]) != 53 {
		return nil
	}
	ulen := int(binary.BigEndian.Uint16(udp[4:6]))
	if ulen < 8 || ulen > len(udp) {
		return nil
	}
	src, sport := [4]byte(pkt[12:16]), binary.BigEndian.Uint16(udp[0:2])
	resp, forward := m.answer(udp[8:ulen])
	if forward {
		m.forward(append([]byte(nil), udp[8:ulen]...), src, sport)
		return []byte{}
	}
	if resp == nil {
		return []byte{} // 无法解析的查询：丢弃，不转发给对端
	}
	return buildUDP4(m.ip.As4(), src, 53, sport, resp)
}

// forward 在后台把查询转发给上游 DNS，收到应答后写回虚拟网卡；所有上游都失败时回 SERVFAIL。
func (m *magicDNS) forward(q []byte, src [4]byte, sport uint16) {
	select {
	case m.inflight <- struct{}{}:
	default:
		return // 转发中的查询太多：丢弃，应用会重试
	}
	go func() {
		defer func() { <-m.inflight }()
		resp := m.exchange(q)
		if resp == nil {
			resp = replyError(q, dnsmessage.RCodeServerFailure)
		}
		if resp != nil {
			m.send(buildUDP4(m.ip.As4(), src, 53, sport, resp))
		}
	}()
}

// exchange 依次向上游 DNS 查询，返回第一个应答；都失败时返回 nil。
func (m *magicDNS) exchange(q []byte) []byte {
	tried := 0
	for _, s := range m.upstream() {
		if !s.IsValid() || s.Addr().Unmap() == m.ip {
			continue // 不能转发给自己
		}
		if tried++; tried > maxDNSUpstreams {
			break
		}
		if resp, err := m.exchangeUDP(s, q); err == nil {
			return resp
		}
	}
	return nil
}

func (m *magicDNS) exchangeUDP(server netip.AddrPort, q []byte) ([]byte, error) {
	d := net.Dialer{Timeout: dnsUpstreamWait}
	if m.protect != nil {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var perr error
			if err := c.Control(func(fd uintptr) { perr = m.protect(int(fd)) }); err != nil {
				return err
			}
			return perr
		}
	}
	conn, err := d.Dial("udp", server.String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(dnsUpstreamWait))
	if _, err := conn.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, maxDNSPacketSize)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		// 只接受 ID 相同的应答（已连接的 UDP 套接字只收这个上游发来的包）
		if n >= 12 && buf[0] == q[0] && buf[1] == q[1] && buf[2]&0x80 != 0 {
			return append([]byte(nil), buf[:n]...), nil
		}
	}
}

// replyError 生成只含问题部分、指定错误码的应答。
func replyError(q []byte, rcode dnsmessage.RCode) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil {
		return nil
	}
	question, err := p.Question()
	if err != nil {
		return nil
	}
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), dnsmessage.Header{ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired,
		RecursionAvailable: true, OpCode: h.OpCode, RCode: rcode})
	b.StartQuestions()
	b.Question(question)
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

// answer 生成 DNS 应答；只回答 .mesh 域名，其他域名返回 REFUSED，有上游时 forward 为 true（由调用者转发）。
func (m *magicDNS) answer(q []byte) (resp []byte, forward bool) {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil || h.Response {
		return nil, false
	}
	question, err := p.Question()
	if err != nil {
		return nil, false
	}
	rh := dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired, OpCode: h.OpCode}
	name := strings.TrimSuffix(strings.ToLower(question.Name.String()), ".")
	var ip netip.Addr
	switch {
	case h.OpCode != 0:
		rh.RCode = dnsmessage.RCodeNotImplemented
	case name != m.suffix && !strings.HasSuffix(name, "."+m.suffix):
		if m.upstream != nil && m.send != nil {
			return nil, true
		}
		rh.RCode = dnsmessage.RCodeRefused
		rh.Authoritative = false
	default:
		var ok bool
		if ip, ok = m.lookup(name); !ok && name != m.suffix {
			rh.RCode = dnsmessage.RCodeNameError
		}
	}
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), rh)
	b.EnableCompression()
	b.StartQuestions()
	b.Question(question)
	b.StartAnswers()
	if ip.IsValid() && question.Class == dnsmessage.ClassINET {
		rr := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60}
		switch question.Type {
		case dnsmessage.TypeA, dnsmessage.TypeALL:
			b.AResource(rr, dnsmessage.AResource{A: ip.As4()})
		}
		// AAAA 等其他类型：NOERROR 且无记录（虚拟网只有 IPv4）
	}
	out, err := b.Finish()
	if err != nil {
		return nil, false
	}
	return out, false
}

// buildUDP4 构造一个 IPv4/UDP 包（含校验和）。
func buildUDP4(src, dst [4]byte, sport, dport uint16, payload []byte) []byte {
	pkt := make([]byte, 28+len(payload))
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:], uint16(len(pkt)))
	pkt[8] = 64 // TTL
	pkt[9] = 17 // UDP
	copy(pkt[12:16], src[:])
	copy(pkt[16:20], dst[:])
	binary.BigEndian.PutUint16(pkt[10:], ^uint16(checksum(pkt[:20], 0)))
	u := pkt[20:]
	binary.BigEndian.PutUint16(u[0:], sport)
	binary.BigEndian.PutUint16(u[2:], dport)
	binary.BigEndian.PutUint16(u[4:], uint16(8+len(payload)))
	copy(u[8:], payload)
	// 伪首部
	var ph [12]byte
	copy(ph[0:4], src[:])
	copy(ph[4:8], dst[:])
	ph[9] = 17
	binary.BigEndian.PutUint16(ph[10:], uint16(8+len(payload)))
	cs := ^uint16(checksum(u, checksum(ph[:], 0)))
	if cs == 0 {
		cs = 0xffff
	}
	binary.BigEndian.PutUint16(u[6:], cs)
	return pkt
}

func checksum(b []byte, initial uint32) uint32 {
	sum := initial
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return sum
}
