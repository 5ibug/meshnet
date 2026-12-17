// Package relay 实现中继：设备打洞失败时，通过它转发 WireGuard 加密包。
// 中继按目标公钥查找连接并转发，只能看到密文。
package relay

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

const (
	readTimeout  = 75 * time.Second // 客户端每 20 秒发一次 Ping
	writeTimeout = 10 * time.Second
	sendQueueLen = 512
	// maxQueueBytes 限制每条连接待发送的字节数。只按帧数限制时，512 个 64KB 的帧就是 32MB，
	// 一个账号开几十条连接互相灌包就能把控制服务器的内存耗尽。
	maxQueueBytes = 1 << 20
	// maxRelayPacket 是转发的单个包的上限。WireGuard 包不超过 MTU（默认 1280）加几十字节，
	// 留足余量；更大的包只可能是恶意的，直接丢弃。
	maxRelayPacket = 16 << 10
)

// Identity 是一条中继连接认证后的身份。
type Identity struct {
	Key  key.Public
	User string
	// Issued / Expires 是票据的签发与到期时间（用设备令牌认证时为零值）。
	// 到期时中继主动断开连接，客户端会换新票据重连。
	Issued, Expires time.Time
}

type Server struct {
	// Auth 根据 Authorization: Bearer 后面的凭据（设备令牌或票据）返回连接身份。
	Auth         func(token string) (Identity, bool)
	OnConnect    func(k key.Public, session string)
	OnDisconnect func(key.Public)
	Logf         func(format string, args ...any)

	mu      sync.Mutex
	clients map[key.Public]*sclient
	stats   map[key.Public]*Stat // 按设备累计的中继流量（进程生命周期内）
}

// Stat 是某台设备经中继转发的流量统计。
type Stat struct {
	BytesSent     uint64 // 该设备发出、经中继转发的字节数
	BytesReceived uint64 // 经中继转发给该设备的字节数
}

// Stats 返回各设备的中继流量统计快照。
func (s *Server) Stats() map[key.Public]Stat {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[key.Public]Stat, len(s.stats))
	for k, v := range s.stats {
		out[k] = *v
	}
	return out
}

func (s *Server) statLocked(k key.Public) *Stat {
	if s.stats == nil {
		s.stats = map[key.Public]*Stat{}
	}
	st := s.stats[k]
	if st == nil {
		st = &Stat{}
		s.stats[k] = st
	}
	return st
}

type sclient struct {
	key     key.Public
	user    string
	id      Identity
	session string
	conn    net.Conn
	out     chan []byte
	queued  atomic.Int64 // out 中待发送的字节数
	done    chan struct{}
	once    sync.Once
}

func (c *sclient) close() {
	c.once.Do(func() {
		close(c.done)
		c.conn.Close()
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), protocol.RelayUpgradeProto) {
		http.Error(w, "需要 Upgrade: "+protocol.RelayUpgradeProto, http.StatusBadRequest)
		return
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, ok := s.Auth(tok)
	if !ok {
		http.Error(w, "登录已失效", http.StatusUnauthorized)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "不支持连接升级", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", protocol.RelayUpgradeProto)
	if err := rw.Flush(); err != nil {
		conn.Close()
		return
	}

	c := &sclient{key: id.Key, user: id.User, id: id, session: r.Header.Get(protocol.RelaySessionHeader), conn: conn, out: make(chan []byte, sendQueueLen), done: make(chan struct{})}
	s.register(c)
	if !id.Expires.IsZero() {
		t := time.AfterFunc(time.Until(id.Expires), c.close)
		defer t.Stop()
	}
	go s.writeLoop(c)
	s.readLoop(c, rw.Reader)
	c.close()
	s.unregister(c)
}

func (s *Server) register(c *sclient) {
	s.mu.Lock()
	if s.clients == nil {
		s.clients = map[key.Public]*sclient{}
	}
	old := s.clients[c.key]
	s.clients[c.key] = c
	s.mu.Unlock()
	if old != nil {
		old.close() // 同一设备重复连接，踢掉旧连接
	}
	s.logf("中继连接: %s user=%s from=%s", c.key.ShortString(), c.user, c.conn.RemoteAddr())
	if s.OnConnect != nil {
		s.OnConnect(c.key, c.session)
	}
}

func (s *Server) unregister(c *sclient) {
	s.mu.Lock()
	cur := s.clients[c.key] == c
	if cur {
		delete(s.clients, c.key)
	}
	s.mu.Unlock()
	// 只有当前连接断开才算离线（被新连接替换的旧连接不算）
	if cur {
		s.logf("中继断开: %s", c.key.ShortString())
		if s.OnDisconnect != nil {
			s.OnDisconnect(c.key)
		}
	}
}

// Kick 断开某设备的中继连接（设备被注销时调用）。
func (s *Server) Kick(k key.Public) {
	s.mu.Lock()
	c := s.clients[k]
	s.mu.Unlock()
	if c != nil {
		c.close()
	}
}

// KickWhere 断开所有满足条件的连接（用于吊销票据）。
func (s *Server) KickWhere(f func(Identity) bool) {
	s.mu.Lock()
	var list []*sclient
	for _, c := range s.clients {
		if f(c.id) {
			list = append(list, c)
		}
	}
	s.mu.Unlock()
	for _, c := range list {
		c.close()
	}
}

// Clients 返回当前连接数。
func (s *Server) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

func (s *Server) readLoop(c *sclient, br *bufio.Reader) {
	for {
		c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		typ, payload, err := ReadFrame(br)
		if err != nil {
			return
		}
		switch typ {
		case protocol.FrameSendPacket:
			if len(payload) < 32 {
				return
			}
			if len(payload)-32 > maxRelayPacket {
				continue
			}
			var dst key.Public
			copy(dst[:], payload[:32])
			s.forward(c, dst, payload[32:])
		case protocol.FramePing:
			s.enqueue(c, EncodeFrame(protocol.FramePong, nil))
		}
	}
}

func (s *Server) forward(src *sclient, dst key.Public, pkt []byte) {
	s.mu.Lock()
	d := s.clients[dst]
	// 访问控制：只允许同一账号内的设备互相转发
	if d == nil || d.user != src.user {
		s.mu.Unlock()
		return
	}
	s.statLocked(src.key).BytesSent += uint64(len(pkt))
	s.statLocked(dst).BytesReceived += uint64(len(pkt))
	s.mu.Unlock()
	frame := make([]byte, protocol.FrameHeaderLen+32+len(pkt))
	frame[0] = protocol.FrameRecvPacket
	binary.BigEndian.PutUint32(frame[1:5], uint32(32+len(pkt)))
	copy(frame[5:37], src.key[:])
	copy(frame[37:], pkt)
	s.enqueue(d, frame)
}

func (s *Server) enqueue(c *sclient, frame []byte) {
	n := int64(len(frame))
	if c.queued.Add(n) > maxQueueBytes {
		c.queued.Add(-n)
		return // 积压太多：丢包（与 UDP 语义一致，由上层 TCP 等重传）
	}
	select {
	case c.out <- frame:
	case <-c.done:
		c.queued.Add(-n)
	default:
		c.queued.Add(-n) // 队列满了直接丢包
	}
}

func (s *Server) writeLoop(c *sclient) {
	bw := bufio.NewWriterSize(c.conn, 64<<10)
	for {
		select {
		case f := <-c.out:
			c.queued.Add(-int64(len(f)))
			c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := bw.Write(f); err != nil {
				c.close()
				return
			}
			if len(c.out) == 0 {
				if err := bw.Flush(); err != nil {
					c.close()
					return
				}
			}
		case <-c.done:
			return
		}
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// ---------- 帧编解码 ----------

func EncodeFrame(typ byte, payload []byte) []byte {
	f := make([]byte, protocol.FrameHeaderLen+len(payload))
	f[0] = typ
	binary.BigEndian.PutUint32(f[1:5], uint32(len(payload)))
	copy(f[5:], payload)
	return f
}

func ReadFrame(r io.Reader) (typ byte, payload []byte, err error) {
	var hdr [protocol.FrameHeaderLen]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > protocol.MaxFramePayload {
		return 0, nil, fmt.Errorf("帧过大: %d", n)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return
	}
	return hdr[0], payload, nil
}
