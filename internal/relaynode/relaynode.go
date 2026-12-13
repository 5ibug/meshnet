// Package relaynode 实现独立中继节点（meshrelay）的核心逻辑：加入控制服务器、
// 定期心跳取回配置与吊销列表、用控制服务器签发的票据认证客户端并转发数据包。
package relaynode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
)

// HeartbeatInterval 是心跳间隔；控制服务器 90 秒收不到心跳就不再把节点下发给客户端。
const HeartbeatInterval = 30 * time.Second

// Config 是节点加入后保存的凭据。
type Config struct {
	Server string `json:"server"`
	ID     int    `json:"id"`
	Secret string `json:"secret"`
}

// Join 用管理后台生成的一次性令牌加入控制服务器，返回节点凭据。
func Join(ctx context.Context, server, token, hostname, version string) (Config, error) {
	server = strings.TrimRight(server, "/")
	var resp protocol.RelayJoinResponse
	err := postJSON(ctx, server+"/api/relay-node/join", "", version, protocol.RelayJoinRequest{Token: token, Hostname: hostname, Version: version}, &resp)
	if err != nil {
		return Config{}, err
	}
	return Config{Server: server, ID: resp.ID, Secret: resp.Secret}, nil
}

// Node 是一个运行中的中继节点。
type Node struct {
	cfg     Config
	version string
	logf    func(string, ...any)
	srv     *relay.Server
	mux     *http.ServeMux

	mu        sync.Mutex
	region    protocol.RelayRegion
	enabled   bool
	ticketKey ed25519.PublicKey
	revoked   map[key.Public]time.Time
}

func New(cfg Config, version string, logf func(string, ...any)) *Node {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	n := &Node{cfg: cfg, version: version, logf: logf}
	n.srv = &relay.Server{Auth: n.auth, Logf: logf}
	n.mux = http.NewServeMux()
	n.mux.Handle("GET /relay", n.srv)
	n.mux.HandleFunc("GET "+protocol.RelayProbePath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
	n.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintln(w, "ok")
	})
	n.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "MeshNet relay %s\n", version)
	})
	return n
}

// ServeHTTP 提供 /relay、/relay/probe、/health。
func (n *Node) ServeHTTP(w http.ResponseWriter, r *http.Request) { n.mux.ServeHTTP(w, r) }

// Stats 返回各设备经本节点转发的流量。
func (n *Node) Stats() map[key.Public]relay.Stat { return n.srv.Stats() }

// CloseConnections 断开所有客户端连接（测试用：模拟节点宕机）。
func (n *Node) CloseConnections() { n.srv.KickWhere(func(relay.Identity) bool { return true }) }

// Region 返回控制服务器下发的本节点配置。
func (n *Node) Region() protocol.RelayRegion {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.region
}

// Host 返回节点地址中的主机名（用于申请证书）。
func (n *Node) Host() string {
	u, err := url.Parse(n.Region().URL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// Start 发送首次心跳（失败时重试直到 ctx 结束），然后在后台定期心跳。
func (n *Node) Start(ctx context.Context) error {
	for backoff := time.Second; ; backoff = min(backoff*2, 30*time.Second) {
		hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := n.Heartbeat(hctx)
		cancel()
		if err == nil {
			break
		}
		n.logf("连接控制服务器 %s 失败: %v，%v 后重试", n.cfg.Server, err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	go n.loop(ctx)
	return nil
}

func (n *Node) loop(ctx context.Context) {
	t := time.NewTicker(HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := n.Heartbeat(hctx); err != nil {
			n.logf("心跳失败: %v", err)
		}
		cancel()
	}
}

func (n *Node) auth(token string) (relay.Identity, bool) {
	n.mu.Lock()
	pub := n.ticketKey
	n.mu.Unlock()
	t, err := relay.VerifyTicket(pub, token, time.Now())
	if err != nil {
		return relay.Identity{}, false
	}
	issued := time.Unix(t.Issued, 0)
	n.mu.Lock()
	rt, revoked := n.revoked[t.NodeKey]
	n.mu.Unlock()
	if revoked && !issued.After(rt) {
		return relay.Identity{}, false
	}
	return relay.Identity{Key: t.NodeKey, User: t.User, Issued: issued, Expires: time.Unix(t.Expires, 0)}, true
}

// Heartbeat 上报状态并取回最新配置；被吊销的设备立即断开。
func (n *Node) Heartbeat(ctx context.Context) error {
	req := protocol.RelayHeartbeatRequest{Version: n.version, Clients: n.srv.Clients(), Stats: map[string]protocol.RelayStat{}}
	for k, st := range n.srv.Stats() {
		req.Stats[k.String()] = protocol.RelayStat{Sent: st.BytesSent, Received: st.BytesReceived}
	}
	var resp protocol.RelayHeartbeatResponse
	auth := fmt.Sprintf("Relay %d:%s", n.cfg.ID, n.cfg.Secret)
	if err := postJSON(ctx, n.cfg.Server+"/api/relay-node/heartbeat", auth, n.version, req, &resp); err != nil {
		return err
	}
	pub, err := relay.ParseTicketKey(resp.TicketKey)
	if err != nil {
		return err
	}
	revoked := map[key.Public]time.Time{}
	for _, r := range resp.Revoked {
		revoked[r.NodeKey] = r.Time
	}
	n.mu.Lock()
	if n.region != resp.Region || n.enabled != resp.Enabled {
		state := "已启用"
		if !resp.Enabled {
			state = "已停用（不再分配给客户端）"
		}
		n.logf("节点配置：%s（%s）%s，%s", resp.Region.Name, resp.Region.Code, resp.Region.URL, state)
	}
	n.region, n.enabled, n.ticketKey, n.revoked = resp.Region, resp.Enabled, pub, revoked
	n.mu.Unlock()
	if len(revoked) > 0 {
		n.srv.KickWhere(func(id relay.Identity) bool {
			t, ok := revoked[id.Key]
			return ok && !id.Issued.After(t)
		})
	}
	return nil
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

func postJSON(ctx context.Context, u, auth, version string, body, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "meshrelay/"+version)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e protocol.ErrorResponse
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
