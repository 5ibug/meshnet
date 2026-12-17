package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// 延迟检测：本机向对端的虚拟 IP 发 ICMP Echo，测量往返时间。
//
// 探测包由引擎直接混入 WireGuard 要发出的包（不经过系统协议栈，不需要原始套接字权限，手机上也能用），
// 回应包在写入虚拟网卡前截获。探测包的数据以 probeMagic 开头：0.7.0 起的客户端收到后直接在引擎里回应
// （不受对端系统防火墙影响，Windows 默认不回应 ping）；更早的客户端由对端系统回应，与普通 ping 相同。

var probeMagic = []byte("meshnet-probe\x00")

const (
	probeCountDefault = 5
	probeCountMax     = 20
	probeInterval     = 300 * time.Millisecond
	probeTimeout      = 2 * time.Second
)

// PingResult 是一次延迟检测的结果。
type PingResult struct {
	Peer string     `json:"peer"` // 对端设备名
	IP   netip.Addr `json:"ip"`
	Sent int        `json:"sent"`
	Recv int        `json:"recv"`
	// RTTs 是每个探测包的往返时间（毫秒），-1 表示超时
	RTTs    []float64 `json:"rtts"`
	MinMs   float64   `json:"min_ms,omitempty"`
	AvgMs   float64   `json:"avg_ms,omitempty"`
	MaxMs   float64   `json:"max_ms,omitempty"`
	LossPct float64   `json:"loss_pct"`
	// 检测结束时的连接方式（见 PeerInfo）
	Path    string    `json:"path"`
	Addr    string    `json:"addr,omitempty"`
	LAN     bool      `json:"lan,omitempty"`
	Relay   string    `json:"relay,omitempty"` // 走中继时经过的中继名称
	Error   string    `json:"error,omitempty"` // 无法检测的原因（对端离线等）
	Started time.Time `json:"started"`
}

// prober 管理进行中的探测。
type prober struct {
	id      uint16
	seq     atomic.Uint32
	pending atomic.Int32 // 进行中的探测数，为 0 时 Write 不必检查回应
	mu      sync.Mutex
	waiters map[uint16]chan struct{}
}

func newProber() *prober {
	var b [2]byte
	rand.Read(b[:])
	return &prober{id: binary.BigEndian.Uint16(b[:]), waiters: map[uint16]chan struct{}{}}
}

// probeRequest 构造一个 ICMP Echo 请求（src → dst）。
func probeRequest(src, dst netip.Addr, id, seq uint16) []byte {
	data := make([]byte, len(probeMagic)+8)
	copy(data, probeMagic)
	binary.BigEndian.PutUint64(data[len(probeMagic):], uint64(time.Now().UnixNano()))
	// 借用 echoReply 构造包，再把类型改成请求并重算校验和
	b := echoReply(echoRequest{src: dst, dst: src, id: id, seq: seq, data: data})
	icmp := b[20:]
	icmp[0], icmp[2], icmp[3] = 8, 0, 0
	cs := ^uint16(checksum(icmp, 0))
	icmp[2], icmp[3] = byte(cs>>8), byte(cs)
	return b
}

// intercept 检查从 WireGuard 收到的包：是本机探测的回应时记录并返回 true（不再交给系统）。
func (p *prober) intercept(pkt []byte) bool {
	if p == nil || p.pending.Load() == 0 || len(pkt) < 28 || pkt[0]>>4 != 4 || pkt[9] != 1 {
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl+8 || pkt[ihl] != 0 /* Echo Reply */ {
		return false
	}
	icmp := pkt[ihl:]
	if binary.BigEndian.Uint16(icmp[4:6]) != p.id {
		return false
	}
	seq := binary.BigEndian.Uint16(icmp[6:8])
	p.mu.Lock()
	ch := p.waiters[seq]
	delete(p.waiters, seq)
	p.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	return true // 本机发出的探测（包括已超时的）的回应都不交给系统
}

// answerProbe 在引擎里直接回应对端发来的探测包（数据以 probeMagic 开头、目标是本机），返回 true 表示已处理。
func answerProbe(pkt []byte, self netip.Addr, out chan<- []byte) bool {
	if len(pkt) < 28+len(probeMagic) || pkt[0]>>4 != 4 || pkt[9] != 1 {
		return false
	}
	req, ok := parseEchoRequest(pkt)
	if !ok || req.dst != self || !bytes.HasPrefix(req.data, probeMagic) {
		return false
	}
	select {
	case out <- echoReply(req):
	default: // 队列满时丢弃，对方看到超时
	}
	return true
}

// ping 向 dst 发送 count 个探测包，返回每个包的往返时间（毫秒，超时为 -1）。
func (p *prober) ping(ctx context.Context, src, dst netip.Addr, count int, out chan<- []byte) ([]float64, error) {
	p.pending.Add(1)
	defer p.pending.Add(-1)
	rtts := make([]float64, count)
	var wg sync.WaitGroup
	for i := range count {
		if i > 0 {
			select {
			case <-time.After(probeInterval):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		seq := uint16(p.seq.Add(1))
		ch := make(chan struct{})
		p.mu.Lock()
		p.waiters[seq] = ch
		p.mu.Unlock()
		start := time.Now()
		select {
		case out <- probeRequest(src, dst, p.id, seq):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTimer(probeTimeout)
			defer t.Stop()
			select {
			case <-ch:
				rtts[i] = float64(time.Since(start).Microseconds()) / 1000
			case <-t.C:
				rtts[i] = -1
			case <-ctx.Done():
				rtts[i] = -1
			}
			p.mu.Lock()
			if p.waiters[seq] == ch {
				delete(p.waiters, seq)
			}
			p.mu.Unlock()
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return rtts, nil
}

var errPeerNotFound = errors.New("没有找到这台设备")

// Ping 检测本机到对端（设备名、MagicDNS 域名或虚拟 IP）的延迟与连接方式。
func (e *engine) Ping(ctx context.Context, peer string, count int) (*PingResult, error) {
	if count <= 0 {
		count = probeCountDefault
	}
	count = min(count, probeCountMax)
	nm := e.netMap()
	if nm == nil {
		return nil, errors.New("还没有连接")
	}
	var target *PeerInfo
	st := e.Status()
	ip, ipErr := netip.ParseAddr(peer)
	for i := range st.Peers {
		p := &st.Peers[i]
		if (ipErr == nil && p.IP == ip) || p.Name == peer || p.DNSName == peer || p.DNSName == peer+"." {
			target = p
			break
		}
	}
	if target == nil {
		return nil, errPeerNotFound
	}
	res := &PingResult{Peer: target.Name, IP: target.IP, Started: time.Now(), RTTs: []float64{}}
	if !target.Online {
		res.Path, res.Error = "offline", "设备不在线"
		return res, nil
	}
	if time.Since(target.LastHandshake) > 2*time.Minute {
		// 隧道没有有效会话：先发一个不计入结果的探测，让 WireGuard 完成握手，否则第一个结果包含握手时间
		if _, err := e.sub.probe.ping(ctx, nm.Self.IP, target.IP, 1, e.sub.out); err != nil {
			return nil, err
		}
	}
	rtts, err := e.sub.probe.ping(ctx, nm.Self.IP, target.IP, count, e.sub.out)
	if err != nil {
		return nil, err
	}
	res.RTTs, res.Sent = rtts, len(rtts)
	var sum float64
	for _, r := range rtts {
		if r < 0 {
			continue
		}
		if res.Recv == 0 || r < res.MinMs {
			res.MinMs = r
		}
		res.MaxMs = max(res.MaxMs, r)
		sum += r
		res.Recv++
	}
	if res.Recv > 0 {
		res.AvgMs = sum / float64(res.Recv)
	}
	res.LossPct = float64(res.Sent-res.Recv) * 100 / float64(res.Sent)
	// 检测期间可能刚建立直连：取结束时的连接方式
	for _, p := range e.Status().Peers {
		if p.IP == target.IP {
			res.Path, res.Addr, res.LAN = p.Path, p.Addr, p.LAN
		}
	}
	if res.Path == "relay" {
		res.Relay = e.homeRelayName()
	}
	return res, nil
}

// homeRelayName 返回本机常驻中继的名称（只有一个中继时为空）。
func (e *engine) homeRelayName() string {
	for _, r := range e.rc.Status() {
		if r.Home {
			return r.Name
		}
	}
	return ""
}
