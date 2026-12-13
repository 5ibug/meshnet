package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

// 常驻中继选择参数。
const (
	probeInterval = 5 * time.Minute
	probeCount    = 3
	probeTimeout  = 5 * time.Second
	// 新区域比当前常驻区域快 25% 以上且快 15ms 以上才切换，避免在相近的区域间来回切换。
	switchRatio  = 0.75
	switchMinGap = 15.0
	// 只用于发包的中继连接空闲这么久后断开。
	idleTimeout = 2 * time.Minute
)

// ManagerOptions 配置 Manager。
type ManagerOptions struct {
	// ServerURL 是控制服务器地址（区域 1 的中继就在这里）。
	ServerURL string
	// Token 是设备令牌，用于连接区域 1。
	Token string
	// Session 是本进程的会话 ID（经区域 1 告知其他设备）。
	Session string
	// Ticket 向控制服务器申请连接其他区域用的票据。
	Ticket func(ctx context.Context) (*protocol.RelayTicketResponse, error)
	// OnChange 在常驻中继变化或连接状态变化时调用（用于立即上报）。
	OnChange func()
	Logf     func(string, ...any)
	// Probe 测量到某个地址的延迟（测试用；为 nil 时用 HTTP 请求 /relay/probe）。
	Probe func(ctx context.Context, url string) (time.Duration, error)
}

// Manager 管理到多个中继区域的连接：
//   - 始终连着区域 1（控制服务器内置中继，在线状态以它为准，兼容只有一个中继的旧服务端）；
//   - 按延迟选一个常驻区域并保持连接，其他设备发给本机的中继包会走这里；
//   - 发包时走对端的常驻区域（按需连接、空闲断开），连不上时退回区域 1。
type Manager struct {
	opts ManagerOptions
	recv chan Packet
	r1   *Client

	mu       sync.Mutex
	ctx      context.Context // Run 的 ctx，Run 之前为 nil
	regions  map[int]protocol.RelayRegion
	order    []int // 区域 ID，按下发顺序
	conns    map[int]*regionConn
	peerHome map[key.Public]int
	home     int // 选定的常驻区域
	latency  map[int]float64
	probed   time.Time

	ticketMu  sync.Mutex
	ticket    string
	ticketExp time.Time

	probeNow chan struct{}
}

type regionConn struct {
	c        *Client
	cancel   context.CancelFunc
	lastSend atomic.Int64 // UnixNano
}

// NewManager 创建 Manager。调用 Run 后开始连接。
func NewManager(o ManagerOptions) *Manager {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	m := &Manager{
		opts:     o,
		recv:     make(chan Packet, 1024),
		regions:  map[int]protocol.RelayRegion{},
		conns:    map[int]*regionConn{},
		peerHome: map[key.Public]int{},
		home:     protocol.RelayRegionControl,
		latency:  map[int]float64{},
		probeNow: make(chan struct{}, 1),
	}
	m.r1 = newClient(o.ServerURL, func(context.Context) (string, error) { return o.Token, nil }, o.Session, o.Logf, m.recv)
	m.r1.onChange = m.changed
	return m
}

func (m *Manager) changed() {
	if m.opts.OnChange != nil {
		m.opts.OnChange()
	}
}

// Recv 返回从所有中继收到的包。
func (m *Manager) Recv() <-chan Packet { return m.recv }

// Connected 报告区域 1 是否已连接（在线状态以它为准）。
func (m *Manager) Connected() bool { return m.r1.Connected() }

// Run 保持所有中继连接，直到 ctx 结束。设备令牌失效时返回 ErrUnauthorized。
func (m *Manager) Run(ctx context.Context) error {
	m.mu.Lock()
	m.ctx = ctx
	for id, rc := range m.conns { // Run 之前就需要的连接
		if rc.cancel == nil {
			m.startLocked(id, rc)
		}
	}
	m.mu.Unlock()
	go m.probeLoop(ctx)
	go m.reapLoop(ctx)
	return m.r1.Run(ctx)
}

// Reconnect 在网络变化后重连所有中继并重新测量延迟。
func (m *Manager) Reconnect() {
	m.r1.Reconnect()
	m.mu.Lock()
	for _, rc := range m.conns {
		rc.c.Reconnect()
	}
	m.mu.Unlock()
	m.triggerProbe()
}

func (m *Manager) triggerProbe() {
	select {
	case m.probeNow <- struct{}{}:
	default:
	}
}

// Send 把包经对端的常驻中继发出；该中继未连上时经区域 1 发出。
func (m *Manager) Send(dst key.Public, pkt []byte) error {
	m.mu.Lock()
	r := m.peerHome[dst]
	var rc *regionConn
	if r > protocol.RelayRegionControl {
		rc = m.connLocked(r)
	}
	m.mu.Unlock()
	if rc != nil {
		rc.lastSend.Store(time.Now().UnixNano())
		if rc.c.Connected() && rc.c.Send(dst, pkt) == nil {
			return nil
		}
	}
	return m.r1.Send(dst, pkt)
}

// connLocked 返回到某区域的连接，没有时创建（区域未知时返回 nil）。
func (m *Manager) connLocked(id int) *regionConn {
	if rc := m.conns[id]; rc != nil {
		return rc
	}
	reg, ok := m.regions[id]
	if !ok || reg.URL == "" {
		return nil
	}
	rc := &regionConn{c: newClient(reg.URL, m.getTicket, "", m.prefixLog(reg), m.recv)}
	rc.c.pin = reg.TLSPin
	rc.lastSend.Store(time.Now().UnixNano())
	rc.c.onChange = m.changed
	m.conns[id] = rc
	if m.ctx != nil {
		m.startLocked(id, rc)
	}
	return rc
}

func (m *Manager) prefixLog(reg protocol.RelayRegion) func(string, ...any) {
	name := reg.Name
	if name == "" {
		name = reg.Code
	}
	return func(f string, a ...any) { m.opts.Logf("[中继 "+name+"] "+f, a...) }
}

func (m *Manager) startLocked(id int, rc *regionConn) {
	ctx, cancel := context.WithCancel(m.ctx)
	rc.cancel = cancel
	go func() {
		for {
			err := rc.c.Run(ctx)
			if ctx.Err() != nil {
				return
			}
			// 票据被拒绝（可能刚被吊销或节点换了公钥）：丢弃缓存的票据，稍后重试
			m.opts.Logf("中继区域 %d 认证失败: %v", id, err)
			m.dropTicket()
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (m *Manager) closeLocked(id int) {
	if rc := m.conns[id]; rc != nil {
		if rc.cancel != nil {
			rc.cancel()
		}
		delete(m.conns, id)
	}
}

// SetNetMap 更新可用的中继区域和各对端的常驻区域。
func (m *Manager) SetNetMap(relays []protocol.RelayRegion, peers []protocol.Node) {
	m.mu.Lock()
	defer m.mu.Unlock()
	regions := map[int]protocol.RelayRegion{}
	var order []int
	for _, r := range relays {
		if r.ID > protocol.RelayRegionControl && r.URL != "" {
			regions[r.ID] = r
			order = append(order, r.ID)
		}
	}
	changed := len(regions) != len(m.regions)
	for id, r := range regions {
		if old, ok := m.regions[id]; !ok || old.URL != r.URL || old.TLSPin != r.TLSPin {
			changed = true
			m.closeLocked(id) // 地址或证书变了，按新配置重连
		}
	}
	for id := range m.regions {
		if _, ok := regions[id]; !ok {
			m.closeLocked(id)
			delete(m.latency, id)
		}
	}
	m.regions, m.order = regions, order
	if _, ok := regions[m.home]; !ok && m.home != protocol.RelayRegionControl {
		m.opts.Logf("常驻中继区域 %d 已下线，改用区域 1", m.home)
		m.home = protocol.RelayRegionControl
	}
	if m.home != protocol.RelayRegionControl {
		m.connLocked(m.home)
	}
	clear(m.peerHome)
	for _, p := range peers {
		if p.HomeRelay > protocol.RelayRegionControl {
			m.peerHome[p.NodeKey] = p.HomeRelay
		}
	}
	if changed && len(regions) > 0 {
		m.triggerProbe()
	}
}

// Home 返回本机当前常驻且已连上的中继区域（未连上时为区域 1）。
func (m *Manager) Home() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.home != protocol.RelayRegionControl {
		if rc := m.conns[m.home]; rc != nil && rc.c.Connected() {
			return m.home
		}
	}
	return protocol.RelayRegionControl
}

// Latencies 返回最近一次测得的各区域延迟（毫秒）。
func (m *Manager) Latencies() map[int]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.latency) == 0 {
		return nil
	}
	out := make(map[int]float64, len(m.latency))
	for k, v := range m.latency {
		out[k] = v
	}
	return out
}

// RegionStatus 是本机到一个中继区域的状态。
type RegionStatus struct {
	ID        int     `json:"id"`
	Code      string  `json:"code,omitempty"`
	Name      string  `json:"name"`
	LatencyMs float64 `json:"latency_ms,omitempty"`
	Connected bool    `json:"connected"`
	Home      bool    `json:"home,omitempty"`
}

// Status 返回各区域的状态（区域 1 在前）。只有区域 1 时返回 nil。
func (m *Manager) Status() []RegionStatus {
	home := m.Home()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.regions) == 0 {
		return nil
	}
	out := []RegionStatus{{ID: protocol.RelayRegionControl, Name: "主服务器", LatencyMs: m.latency[protocol.RelayRegionControl],
		Connected: m.r1.Connected(), Home: home == protocol.RelayRegionControl}}
	for _, id := range m.order {
		r := m.regions[id]
		st := RegionStatus{ID: id, Code: r.Code, Name: r.Name, LatencyMs: m.latency[id], Home: home == id}
		if rc := m.conns[id]; rc != nil {
			st.Connected = rc.c.Connected()
		}
		out = append(out, st)
	}
	return out
}

// ---------- 票据 ----------

func (m *Manager) getTicket(ctx context.Context) (string, error) {
	m.ticketMu.Lock()
	defer m.ticketMu.Unlock()
	// 留出余量：快到期的票据连上后很快会被断开
	if m.ticket != "" && time.Until(m.ticketExp) > 10*time.Minute {
		return m.ticket, nil
	}
	if m.opts.Ticket == nil {
		return "", errors.New("没有获取中继票据的方法")
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	t, err := m.opts.Ticket(tctx)
	if err != nil {
		return "", fmt.Errorf("获取中继票据: %w", err)
	}
	m.ticket, m.ticketExp = t.Ticket, t.Expires
	return m.ticket, nil
}

func (m *Manager) dropTicket() {
	m.ticketMu.Lock()
	m.ticket = ""
	m.ticketMu.Unlock()
}

// ---------- 选择常驻区域 ----------

func (m *Manager) probeLoop(ctx context.Context) {
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.probeNow:
			// 合并短时间内的多次触发（网络变化时常常连续触发）
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		case <-t.C:
		}
		m.probeOnce(ctx)
	}
}

func (m *Manager) probeOnce(ctx context.Context) {
	m.mu.Lock()
	targets := map[int]protocol.RelayRegion{}
	for id, r := range m.regions {
		targets[id] = r
	}
	m.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	targets[protocol.RelayRegionControl] = protocol.RelayRegion{ID: protocol.RelayRegionControl, URL: m.opts.ServerURL}

	var wg sync.WaitGroup
	var lmu sync.Mutex
	lat := map[int]float64{}
	for id, r := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := m.probe(ctx, r.URL, r.TLSPin); err == nil {
				lmu.Lock()
				lat[id] = float64(d.Microseconds()) / 1000
				lmu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}

	m.mu.Lock()
	m.latency, m.probed = lat, time.Now()
	cur := m.home
	next := chooseHome(cur, lat)
	if _, ok := m.regions[next]; !ok {
		next = protocol.RelayRegionControl
	}
	if next != cur {
		m.home = next
		if next != protocol.RelayRegionControl {
			m.connLocked(next)
		}
		m.opts.Logf("常驻中继切换为 %s（%s）", m.regionNameLocked(next), fmtLatency(lat))
	}
	m.mu.Unlock()
	if next != cur {
		m.changed()
	}
}

func (m *Manager) regionNameLocked(id int) string {
	if r, ok := m.regions[id]; ok && r.Name != "" {
		return r.Name
	}
	if id == protocol.RelayRegionControl {
		return "主服务器"
	}
	return fmt.Sprintf("区域 %d", id)
}

func fmtLatency(lat map[int]float64) string {
	ids := make([]int, 0, len(lat))
	for id := range lat {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	s := ""
	for i, id := range ids {
		if i > 0 {
			s += "，"
		}
		s += fmt.Sprintf("区域 %d: %.0fms", id, lat[id])
	}
	return s
}

// chooseHome 根据延迟决定常驻区域：当前区域不可达时换到最快的；否则只有明显更快才换。
func chooseHome(cur int, lat map[int]float64) int {
	best, bestLat := 0, 0.0
	ids := make([]int, 0, len(lat))
	for id := range lat {
		ids = append(ids, id)
	}
	slices.Sort(ids) // 延迟相同时选 ID 小的，结果稳定
	for _, id := range ids {
		if best == 0 || lat[id] < bestLat {
			best, bestLat = id, lat[id]
		}
	}
	if best == 0 {
		return cur // 全部探测失败（多半是断网了），保持不变
	}
	curLat, ok := lat[cur]
	if !ok {
		return best
	}
	if best != cur && bestLat < curLat*switchRatio && curLat-bestLat > switchMinGap {
		return best
	}
	return cur
}

func (m *Manager) probe(ctx context.Context, base, pin string) (time.Duration, error) {
	u, err := url.Parse(base)
	if err != nil {
		return 0, err
	}
	target := u.JoinPath(protocol.RelayProbePath).String()
	if m.opts.Probe != nil {
		return m.opts.Probe(ctx, target)
	}
	hc := probeClient(u.Hostname(), pin)
	defer hc.CloseIdleConnections()
	// 第一次请求包含建连和 TLS 握手，取多次里最快的一次作为往返延迟
	var best time.Duration
	var lastErr error
	for range probeCount {
		start := time.Now()
		req, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
		resp, err := hc.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("%s", resp.Status)
			continue
		}
		if d := time.Since(start); best == 0 || d < best {
			best = d
		}
	}
	if best == 0 {
		return 0, lastErr
	}
	return best, nil
}

// reapLoop 断开空闲的非常驻中继连接。
func (m *Manager) reapLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cutoff := time.Now().Add(-idleTimeout).UnixNano()
		m.mu.Lock()
		for id, rc := range m.conns {
			if id != m.home && rc.lastSend.Load() < cutoff {
				m.closeLocked(id)
			}
		}
		m.mu.Unlock()
	}
}
