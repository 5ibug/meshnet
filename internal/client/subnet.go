package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// 子网路由的转发端。
//
// 其他设备发往本机所转发网段（如家里的 192.168.1.0/24）的包经 WireGuard 解密后写入虚拟网卡，
// 在这里被截获，交给用户态 TCP/IP 协议栈（gVisor）处理：协议栈代替局域网设备完成握手，
// 本机再用普通套接字连接真正的局域网设备，双向转发数据。
//
// 这样不需要开启系统的 IP 转发、也不需要配置 NAT（iptables / pf / Windows NAT），
// 三个系统的做法完全相同；局域网设备看到的连接来自本机，不需要给它们配置回程路由。
// ping（ICMP Echo）由本机真实地 ping 目标，收到回应后再伪造回应包发回。

const (
	subnetDialTimeout = 5 * time.Second
	subnetUDPIdle     = 2 * time.Minute
	subnetPingTimeout = 3 * time.Second
)

// subnetForwarder 管理用户态协议栈；转发的网段为空时不创建协议栈。
type subnetForwarder struct {
	mtu  int
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	ping func(ctx context.Context, dst netip.Addr, id, seq uint16, data []byte) bool
	logf func(string, ...any)

	ctx    context.Context
	cancel context.CancelFunc
	out    chan []byte // 协议栈、ping 或延迟检测产生的、要发给对端的 IP 包
	probe  *prober     // 本机发起的延迟检测

	prefixes atomic.Pointer[[]netip.Prefix]
	self     atomic.Pointer[netip.Addr]

	mu    sync.Mutex
	stack *stack.Stack
	ep    *channel.Endpoint
}

func newSubnetForwarder(mtu int, dial func(ctx context.Context, network, addr string) (net.Conn, error), logf func(string, ...any)) *subnetForwarder {
	if dial == nil {
		d := &net.Dialer{}
		dial = d.DialContext
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &subnetForwarder{mtu: mtu, dial: dial, ping: systemPing, logf: logf, ctx: ctx, cancel: cancel, out: make(chan []byte, 512), probe: newProber()}
	empty := []netip.Prefix{}
	f.prefixes.Store(&empty)
	return f
}

// setPrefixes 设置本机转发的网段（网络地图中本机已批准的子网路由）。
func (f *subnetForwarder) setPrefixes(ps []netip.Prefix, self netip.Addr) {
	ps = slices.Clone(ps)
	f.self.Store(&self)
	old := *f.prefixes.Load()
	if slices.Equal(old, ps) {
		return
	}
	if len(ps) > 0 {
		if err := f.ensureStack(); err != nil {
			f.logf("子网路由：启动用户态协议栈失败: %v", err)
			return
		}
	}
	f.prefixes.Store(&ps)
	if len(ps) > 0 {
		f.logf("子网路由：本机为其他设备转发 %v", ps)
	} else if len(old) > 0 {
		f.logf("子网路由：本机停止转发")
	}
}

// consume 处理从 WireGuard 收到的包：延迟检测的探测与回应、发往转发网段的包。返回 true 表示已处理，不再交给系统。
func (f *subnetForwarder) consume(pkt []byte, active bool) bool {
	if len(pkt) >= 20 && pkt[0]>>4 == 4 && pkt[9] == 1 /* ICMP */ {
		if f.probe.intercept(pkt) {
			return true
		}
		if self := f.self.Load(); self != nil && answerProbe(pkt, *self, f.out) {
			return true
		}
	}
	return active && f.handle(pkt)
}

func (f *subnetForwarder) active() bool { return len(*f.prefixes.Load()) > 0 }

// allowed 判断目标地址是否在本机转发的网段内。
func (f *subnetForwarder) allowed(a netip.Addr) bool {
	if self := f.self.Load(); self != nil && a == *self {
		return false
	}
	for _, p := range *f.prefixes.Load() {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (f *subnetForwarder) ensureStack() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stack != nil {
		return nil
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	sack := tcpip.TCPSACKEnabled(true)
	s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)
	ep := channel.New(1024, uint32(f.mtu), "")
	if err := s.CreateNIC(1, ep); err != nil {
		return errors.New(err.String())
	}
	// 混杂模式 + 允许伪造源地址：协议栈接收发往任意地址的包，并以这些地址的身份回应
	s.SetPromiscuousMode(1, true)
	s.SetSpoofing(1, true)
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})

	tcpFwd := tcp.NewForwarder(s, 0, 1024, f.handleTCP)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)
	udpFwd := udp.NewForwarder(s, f.handleUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)

	f.stack, f.ep = s, ep
	go f.outLoop(ep)
	return nil
}

// outLoop 把协议栈发出的包交给虚拟网卡包装层，由 WireGuard 发回对端。
func (f *subnetForwarder) outLoop(ep *channel.Endpoint) {
	for {
		pkt := ep.ReadContext(f.ctx)
		if pkt == nil {
			return
		}
		v := pkt.ToView()
		b := slices.Clone(v.AsSlice())
		v.Release()
		pkt.DecRef()
		select {
		case f.out <- b:
		case <-f.ctx.Done():
			return
		}
	}
}

// handle 处理一个从对端收到的 IP 包；属于本机转发的网段时接管并返回 true。
func (f *subnetForwarder) handle(pkt []byte) bool {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return false
	}
	dst := netip.AddrFrom4([4]byte(pkt[16:20]))
	if !f.allowed(dst) {
		return false
	}
	if req, ok := parseEchoRequest(pkt); ok {
		go f.answerPing(req)
		return true
	}
	f.mu.Lock()
	ep := f.ep
	f.mu.Unlock()
	if ep == nil {
		return true
	}
	pb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pkt)})
	ep.InjectInbound(header.IPv4ProtocolNumber, pb)
	pb.DecRef()
	return true
}

func addrOf(a tcpip.Address) netip.Addr { return netip.AddrFrom4(a.As4()) }

func (f *subnetForwarder) handleTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	dst := netip.AddrPortFrom(addrOf(id.LocalAddress), id.LocalPort)
	if !f.allowed(dst.Addr()) {
		r.Complete(true)
		return
	}
	// 先连接真正的目标：连不上时回 RST，对方立即得知“连接被拒绝”
	ctx, cancel := context.WithTimeout(f.ctx, subnetDialTimeout)
	c, err := f.dial(ctx, "tcp", dst.String())
	cancel()
	if err != nil {
		r.Complete(true)
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		r.Complete(true)
		c.Close()
		return
	}
	r.Complete(false)
	ep.SocketOptions().SetKeepAlive(true)
	go proxyTCP(gonet.NewTCPConn(&wq, ep), c)
}

type closeWriter interface{ CloseWrite() error }

// proxyTCP 双向转发，一个方向结束时半关闭另一端，两个方向都结束后关闭连接。
func proxyTCP(a, b net.Conn) {
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

func (f *subnetForwarder) handleUDP(r *udp.ForwarderRequest) {
	id := r.ID()
	dst := netip.AddrPortFrom(addrOf(id.LocalAddress), id.LocalPort)
	if !f.allowed(dst.Addr()) {
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq) // 第一个包已放进该端点的接收队列
	if terr != nil {
		return
	}
	gc := gonet.NewUDPConn(&wq, ep)
	go func() {
		ctx, cancel := context.WithTimeout(f.ctx, subnetDialTimeout)
		c, err := f.dial(ctx, "udp", dst.String())
		cancel()
		if err != nil {
			gc.Close()
			return
		}
		proxyUDP(gc, c)
	}()
}

// proxyUDP 双向转发 UDP，任一方向空闲 subnetUDPIdle 后结束。
func proxyUDP(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		buf := make([]byte, 65535)
		for {
			src.SetReadDeadline(time.Now().Add(subnetUDPIdle))
			n, err := src.Read(buf)
			if err != nil {
				break
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				break
			}
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	a.Close()
	b.Close()
	<-done
}

func (f *subnetForwarder) close() {
	f.cancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stack != nil {
		f.ep.Close()
		f.stack.Close()
		f.stack, f.ep = nil, nil
	}
}

// ---------- ping ----------

type echoRequest struct {
	src, dst netip.Addr
	id, seq  uint16
	data     []byte
}

// parseEchoRequest 解析 IPv4 ICMP Echo 请求。
func parseEchoRequest(pkt []byte) (echoRequest, bool) {
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl+8 || pkt[9] != 1 /* ICMP */ || pkt[ihl] != 8 /* Echo */ || pkt[ihl+1] != 0 {
		return echoRequest{}, false
	}
	// 分片的包不处理
	if pkt[6]&0x20 != 0 || (int(pkt[6]&0x1f)<<8|int(pkt[7])) != 0 {
		return echoRequest{}, false
	}
	icmp := pkt[ihl:]
	return echoRequest{
		src:  netip.AddrFrom4([4]byte(pkt[12:16])),
		dst:  netip.AddrFrom4([4]byte(pkt[16:20])),
		id:   uint16(icmp[4])<<8 | uint16(icmp[5]),
		seq:  uint16(icmp[6])<<8 | uint16(icmp[7]),
		data: slices.Clone(icmp[8:]),
	}, true
}

// echoReply 构造对 req 的 ICMP Echo 回应（以目标设备的身份发回）。
func echoReply(req echoRequest) []byte {
	b := make([]byte, 20+8+len(req.data))
	b[0] = 0x45
	total := len(b)
	b[2], b[3] = byte(total>>8), byte(total)
	b[8] = 64 // TTL
	b[9] = 1  // ICMP
	src, dst := req.dst.As4(), req.src.As4()
	copy(b[12:16], src[:])
	copy(b[16:20], dst[:])
	cs := ^uint16(checksum(b[:20], 0))
	b[10], b[11] = byte(cs>>8), byte(cs)
	icmp := b[20:]
	icmp[0] = 0 // Echo Reply
	icmp[4], icmp[5] = byte(req.id>>8), byte(req.id)
	icmp[6], icmp[7] = byte(req.seq>>8), byte(req.seq)
	copy(icmp[8:], req.data)
	cs = ^uint16(checksum(icmp, 0))
	icmp[2], icmp[3] = byte(cs>>8), byte(cs)
	return b
}

func (f *subnetForwarder) answerPing(req echoRequest) {
	ctx, cancel := context.WithTimeout(f.ctx, subnetPingTimeout)
	defer cancel()
	if !f.ping(ctx, req.dst, req.id, req.seq, req.data) {
		return // 目标没有回应：不回包，对方看到超时，与直接 ping 局域网设备一致
	}
	select {
	case f.out <- echoReply(req):
	case <-f.ctx.Done():
	}
}

// ---------- 虚拟网卡包装层 ----------

// subnetTUN 截获发往本机转发网段的包交给 subnetForwarder，并把它产生的回应包混入 WireGuard 从网卡读到的包中。
//
// WireGuard 只通过 Read 获取要发出的包，而系统网卡的 Read 会一直阻塞到有包为止，
// 所以用一个后台 goroutine 读取系统网卡，Read 同时等待两个来源。
type subnetTUN struct {
	tun.Device
	fwd *subnetForwarder
	mtu int

	once   sync.Once
	rd     chan readResult
	ack    chan struct{}
	pbufs  [][]byte
	psizes []int
	closed chan struct{}
	close1 sync.Once
}

type readResult struct {
	n   int
	err error
}

func wrapSubnet(dev tun.Device, fwd *subnetForwarder, mtu int) *subnetTUN {
	return &subnetTUN{Device: dev, fwd: fwd, mtu: mtu, rd: make(chan readResult), ack: make(chan struct{}), closed: make(chan struct{})}
}

func (t *subnetTUN) pump(n, offset int) {
	t.pbufs = make([][]byte, n)
	t.psizes = make([]int, n)
	for i := range t.pbufs {
		t.pbufs[i] = make([]byte, offset+max(t.mtu, 1500)+512)
	}
	for {
		cnt, err := t.Device.Read(t.pbufs, t.psizes, offset)
		select {
		case t.rd <- readResult{cnt, err}:
		case <-t.closed:
			return
		}
		select {
		case <-t.ack: // Read 已拷贝完，缓冲区可以复用
		case <-t.closed:
			return
		}
		if err != nil && (errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed)) {
			return
		}
	}
}

func (t *subnetTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	t.once.Do(func() { go t.pump(len(bufs), offset) })
	select {
	case pkt := <-t.fwd.out:
		n := 0
		for {
			copy(bufs[n][offset:], pkt)
			sizes[n] = len(pkt)
			n++
			if n == len(bufs) {
				return n, nil
			}
			select {
			case pkt = <-t.fwd.out:
				continue
			default:
			}
			return n, nil
		}
	case r := <-t.rd:
		n := min(r.n, len(bufs))
		for i := 0; i < n; i++ {
			sizes[i] = copy(bufs[i][offset:], t.pbufs[i][offset:offset+t.psizes[i]])
		}
		select {
		case t.ack <- struct{}{}:
		case <-t.closed: // 关闭时 pump 可能已经退出，不再等 ack
		}
		return n, r.err
	case <-t.closed:
		return 0, os.ErrClosed
	}
}

func (t *subnetTUN) Write(bufs [][]byte, offset int) (int, error) {
	active := t.fwd.active()
	var keep [][]byte // 有包被截获时才分配：要交给系统的包
	for i, b := range bufs {
		if !t.fwd.consume(b[offset:], active) {
			if keep != nil {
				keep = append(keep, b)
			}
			continue
		}
		if keep == nil {
			keep = append(make([][]byte, 0, len(bufs)), bufs[:i]...)
		}
	}
	if keep == nil {
		return t.Device.Write(bufs, offset)
	}
	if len(keep) > 0 {
		if _, err := t.Device.Write(keep, offset); err != nil {
			return 0, err
		}
	}
	return len(bufs), nil
}

func (t *subnetTUN) Close() error {
	t.close1.Do(func() { close(t.closed) })
	return t.Device.Close()
}
