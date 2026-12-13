package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

const pingInterval = 20 * time.Second

var (
	ErrNotConnected = errors.New("中继未连接")
	ErrUnauthorized = errors.New("中继认证失败（登录已失效）")
)

// Packet 是从中继收到的一个包。
type Packet struct {
	Src  key.Public
	Data []byte
}

// Client 维持与中继的长连接，断线自动重连。
type Client struct {
	serverURL string
	cred      func(context.Context) (string, error) // 返回 Authorization: Bearer 后面的凭据
	session   string
	logf      func(string, ...any)
	recv      chan Packet
	onChange  func() // 连接建立 / 断开时调用（可为 nil）
	pin       string // 不为空时只信任该公钥指纹的证书（独立中继节点的自签证书）

	mu        sync.Mutex // 保护 conn 与写操作
	conn      net.Conn
	connected atomic.Bool
	reconnect atomic.Bool
}

// Reconnect 立即断开当前连接并重连（网络变化后旧 TCP 连接多半已失效，不必等超时）。
func (c *Client) Reconnect() {
	c.reconnect.Store(true)
	c.mu.Lock()
	if c.conn != nil {
		c.conn.Close()
	}
	c.mu.Unlock()
}

// session 是本进程的会话 ID，会通过控制面告知其他设备（可为空）。
func NewClient(serverURL, token, session string, logf func(string, ...any)) *Client {
	return newClient(serverURL, func(context.Context) (string, error) { return token, nil }, session, logf, make(chan Packet, 1024))
}

func newClient(serverURL string, cred func(context.Context) (string, error), session string, logf func(string, ...any), recv chan Packet) *Client {
	return &Client{serverURL: serverURL, cred: cred, session: session, logf: logf, recv: recv}
}

func (c *Client) changed() {
	if c.onChange != nil {
		c.onChange()
	}
}

func (c *Client) Recv() <-chan Packet { return c.recv }

func (c *Client) Connected() bool { return c.connected.Load() }

// Send 把一个 WireGuard 包发给目标设备。未连接时直接返回错误（相当于丢包）。
func (c *Client) Send(dst key.Public, pkt []byte) error {
	frame := make([]byte, protocol.FrameHeaderLen+32+len(pkt))
	frame[0] = protocol.FrameSendPacket
	binary.BigEndian.PutUint32(frame[1:5], uint32(32+len(pkt)))
	copy(frame[5:37], dst[:])
	copy(frame[37:], pkt)
	return c.write(frame)
}

func (c *Client) write(frame []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return ErrNotConnected
	}
	c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.conn.Write(frame)
	if err != nil {
		c.conn.Close()
	}
	return err
}

// Run 持续保持连接，直到 ctx 结束。认证失败时返回 ErrUnauthorized。
func (c *Client) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		start := time.Now()
		err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrUnauthorized) {
			return err
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		if c.reconnect.Swap(false) {
			c.logf("网络变化，重新连接中继")
			backoff = time.Second
			continue
		}
		c.logf("中继连接断开: %v，%v 后重连", err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (c *Client) runOnce(ctx context.Context) error {
	conn, br, err := c.dial(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	c.connected.Store(true)
	c.logf("中继已连接: %s", conn.RemoteAddr())
	c.changed()

	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer func() {
		c.connected.Store(false)
		c.mu.Lock()
		c.conn = nil
		c.mu.Unlock()
		conn.Close()
		c.changed()
	}()

	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if c.write(EncodeFrame(protocol.FramePing, nil)) != nil {
					return
				}
			case <-done:
				return
			}
		}
	}()

	for {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		typ, payload, err := ReadFrame(br)
		if err != nil {
			return err
		}
		if typ != protocol.FrameRecvPacket || len(payload) < 32 {
			continue
		}
		var p Packet
		copy(p.Src[:], payload[:32])
		p.Data = payload[32:]
		select {
		case c.recv <- p:
		default: // 上层处理不过来，丢包
		}
	}
}

func (c *Client) dial(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	u, err := url.Parse(c.serverURL)
	if err != nil {
		return nil, nil, err
	}
	token, err := c.cred(ctx)
	if err != nil {
		return nil, nil, err
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "https" {
			host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var conn net.Conn
	switch u.Scheme {
	case "https":
		// 与控制面 HTTP 请求使用相同的 TLS 配置（默认即系统根证书）
		var tc *tls.Config
		if c.pin != "" {
			tc = PinnedTLSConfig(u.Hostname(), c.pin)
		} else {
			tc = &tls.Config{}
			if t, ok := http.DefaultTransport.(*http.Transport); ok && t.TLSClientConfig != nil {
				tc = t.TLSClientConfig.Clone()
			}
			tc.ServerName = u.Hostname()
		}
		tc.NextProtos = []string{"http/1.1"} // 连接要被接管，必须是 HTTP/1.1
		conn, err = (&tls.Dialer{NetDialer: d, Config: tc}).DialContext(ctx, "tcp", host)
	case "http":
		conn, err = d.DialContext(ctx, "tcp", host)
	default:
		return nil, nil, fmt.Errorf("不支持的地址协议: %s", u.Scheme)
	}
	if err != nil {
		return nil, nil, err
	}

	req, _ := http.NewRequest("GET", u.JoinPath("/relay").String(), nil)
	req.Header.Set("Upgrade", protocol.RelayUpgradeProto)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Authorization", "Bearer "+token)
	if c.session != "" {
		req.Header.Set(protocol.RelaySessionHeader, c.session)
	}
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	resp.Body.Close()
	conn.SetDeadline(time.Time{})
	switch resp.StatusCode {
	case http.StatusSwitchingProtocols:
		return conn, br, nil
	case http.StatusUnauthorized:
		conn.Close()
		return nil, nil, ErrUnauthorized
	default:
		conn.Close()
		return nil, nil, fmt.Errorf("中继握手失败: %s", resp.Status)
	}
}
