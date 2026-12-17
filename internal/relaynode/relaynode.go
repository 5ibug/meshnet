// Package relaynode 实现独立中继节点（meshrelay）的核心逻辑：加入控制服务器、
// 定期心跳取回配置与吊销列表、用控制服务器签发的票据认证客户端并转发数据包、
// 自签证书与自动续签、STUN 服务、自动升级。
package relaynode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
	"github.com/5ibug/meshnet/internal/stun"
	"github.com/5ibug/meshnet/internal/update"
)

// HeartbeatInterval 是心跳间隔；控制服务器 90 秒收不到心跳就不再把节点下发给客户端。
const HeartbeatInterval = 30 * time.Second

// 自动升级失败后，至少隔这么久再试。
const updateRetry = time.Hour

// Config 是节点加入后保存的凭据（以及最近一次从控制服务器取回的节点配置，供安装脚本读取端口）。
type Config struct {
	Server string               `json:"server"`
	ID     int                  `json:"id"`
	Secret string               `json:"secret"`
	Region protocol.RelayRegion `json:"region,omitempty"`
}

// Join 用管理后台生成的一次性令牌加入控制服务器，返回节点凭据。
func Join(ctx context.Context, server, token, hostname, version string) (Config, error) {
	server = strings.TrimRight(server, "/")
	var resp protocol.RelayJoinResponse
	err := postJSON(ctx, server+"/api/relay-node/join", "", version, protocol.RelayJoinRequest{Token: token, Hostname: hostname, Version: version}, &resp)
	if err != nil {
		return Config{}, err
	}
	return Config{Server: server, ID: resp.ID, Secret: resp.Secret, Region: resp.Region}, nil
}

// Ports 返回节点地址中的 TCP 端口（未写端口时 https 为 443、http 为 80）。
func Ports(r protocol.RelayRegion) (tcp int, err error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" {
		return 0, fmt.Errorf("节点地址无效: %q", r.URL)
	}
	if p := u.Port(); p != "" {
		return strconv.Atoi(p)
	}
	if u.Scheme == "http" {
		return 80, nil
	}
	return 443, nil
}

// Options 配置节点。
type Options struct {
	Version string
	// StateDir 保存 TLS 私钥；为空时私钥只在内存中（每次启动指纹都会变，测试用）。
	StateDir string
	// CertFile / KeyFile 指定证书文件时不使用自签证书。
	CertFile, KeyFile string
	// Exe 是本程序的路径，自动升级时替换它；为空时不自动升级。
	Exe string
	// Restart 在需要重启时调用（端口变化、升级完成）。为空时只记日志。
	Restart func(reason string)
	// OnRegion 在节点配置变化时调用（用于保存到配置文件）。
	OnRegion func(protocol.RelayRegion)
	Logf     func(string, ...any)
}

// Node 是一个运行中的中继节点。
type Node struct {
	cfg  Config
	opts Options
	logf func(string, ...any)
	srv  *relay.Server
	mux  *http.ServeMux
	cert *certManager

	mu        sync.Mutex
	region    protocol.RelayRegion
	started   protocol.RelayRegion // 启动时的配置：端口变化需要重启才能生效
	enabled   bool
	ticketKey ed25519.PublicKey
	onlyUser  string // 用户自建的节点：只接受这个账号的票据（来自心跳）
	revoked   map[key.Public]time.Time
	stunPort  int
	stunErr   string
	updateErr string
	updateAt  time.Time // 上次尝试升级的时间

	updating   atomic.Bool
	restarting atomic.Bool
}

func New(cfg Config, o Options) *Node {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	n := &Node{cfg: cfg, opts: o, logf: o.Logf,
		cert: &certManager{stateDir: o.StateDir, certFile: o.CertFile, keyFile: o.KeyFile, now: time.Now}}
	n.srv = &relay.Server{Auth: n.auth, Logf: o.Logf}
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
		fmt.Fprintf(w, "MeshNet relay %s\n", o.Version)
	})
	return n
}

// ServeHTTP 提供 /relay、/relay/probe、/health。
func (n *Node) ServeHTTP(w http.ResponseWriter, r *http.Request) { n.mux.ServeHTTP(w, r) }

// TLSConfig 返回节点 HTTPS 服务的 TLS 配置（证书自动续签，不需要重启）。
func (n *Node) TLSConfig() *tls.Config {
	return &tls.Config{
		GetCertificate: n.cert.getCertificate,
		NextProtos:     []string{"http/1.1"}, // 中继连接会被接管，只能走 HTTP/1.1
		MinVersion:     tls.VersionTLS12,
	}
}

// TLSStatus 返回当前证书的状态。
func (n *Node) TLSStatus() *protocol.RelayTLSStatus { return n.cert.status() }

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

// Host 返回节点地址中的主机名。
func (n *Node) Host() string {
	u, err := url.Parse(n.Region().URL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// Start 发送首次心跳（失败时重试直到 ctx 结束）、准备证书，然后在后台定期心跳。
func (n *Node) Start(ctx context.Context) error {
	// 用上次保存的地址先准备好证书，第一次心跳就能带上指纹
	if u, err := url.Parse(n.cfg.Region.URL); err == nil && u.Hostname() != "" {
		if err := n.cert.ensure(u.Hostname()); err != nil {
			n.logf("准备证书失败: %v", err)
		}
	}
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
	n.mu.Lock()
	n.started = n.region
	n.mu.Unlock()
	if err := n.cert.ensure(n.Host()); err != nil {
		return fmt.Errorf("准备证书失败: %w", err)
	}
	if st := n.cert.status(); st != nil {
		n.logf("证书：%s，指纹 %s，有效期至 %s", st.Mode, st.Pin, st.NotAfter.Format("2006-01-02"))
	}
	// 立即上报证书指纹，客户端才能连接
	hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	n.Heartbeat(hctx)
	cancel()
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
		if err := n.cert.ensure(n.Host()); err != nil {
			n.logf("证书更新失败: %v", err)
		}
		hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := n.Heartbeat(hctx); err != nil {
			n.logf("心跳失败: %v", err)
		}
		cancel()
	}
}

// ServeSTUN 在 pc 上提供 STUN 服务（告诉客户端它的公网地址），直到 pc 被关闭。
func (n *Node) ServeSTUN(pc net.PacketConn) {
	if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
		n.mu.Lock()
		n.stunPort, n.stunErr = ua.Port, ""
		n.mu.Unlock()
	}
	buf := make([]byte, 1500)
	for {
		nr, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		ap := ua.AddrPort()
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		if resp := stun.Response(buf[:nr], ap); resp != nil {
			pc.WriteTo(resp, addr)
		}
	}
}

// SetSTUNError 记录 STUN 端口监听失败的原因（在管理后台显示）。
func (n *Node) SetSTUNError(err error) {
	n.mu.Lock()
	n.stunPort, n.stunErr = 0, err.Error()
	n.mu.Unlock()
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
	only := n.onlyUser
	n.mu.Unlock()
	if revoked && !issued.After(rt) {
		return relay.Identity{}, false
	}
	if only != "" && t.User != only {
		return relay.Identity{}, false // 用户自建的节点不给其他账号用
	}
	return relay.Identity{Key: t.NodeKey, User: t.User, Issued: issued, Expires: time.Unix(t.Expires, 0)}, true
}

// Heartbeat 上报状态并取回最新配置；被吊销的设备立即断开；有新版本时在后台升级。
func (n *Node) Heartbeat(ctx context.Context) error {
	n.mu.Lock()
	req := protocol.RelayHeartbeatRequest{Version: n.opts.Version, Arch: runtime.GOARCH, Clients: n.srv.Clients(),
		STUNPort: n.stunPort, STUNError: n.stunErr, UpdateError: n.updateErr, Stats: map[string]protocol.RelayStat{}}
	n.mu.Unlock()
	req.TLS = n.cert.status()
	for k, st := range n.srv.Stats() {
		req.Stats[k.String()] = protocol.RelayStat{Sent: st.BytesSent, Received: st.BytesReceived}
	}
	var resp protocol.RelayHeartbeatResponse
	auth := fmt.Sprintf("Relay %d:%s", n.cfg.ID, n.cfg.Secret)
	if err := postJSON(ctx, n.cfg.Server+"/api/relay-node/heartbeat", auth, n.opts.Version, req, &resp); err != nil {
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
	// 证书指纹由节点上报、控制服务器下发，节点本身不需要知道
	resp.Region.TLSPin = ""
	n.mu.Lock()
	changed := n.region != resp.Region
	if changed || n.enabled != resp.Enabled {
		state := "已启用"
		if !resp.Enabled {
			state = "已停用（不再分配给客户端）"
		}
		stunDesc := "无 STUN"
		if resp.Region.STUNPort > 0 {
			stunDesc = fmt.Sprintf("STUN UDP %d", resp.Region.STUNPort)
		}
		n.logf("节点配置：%s（%s）%s，%s，%s", resp.Region.Name, resp.Region.Code, resp.Region.URL, stunDesc, state)
	}
	if n.onlyUser != resp.User && resp.User != "" {
		n.logf("这是账号 %s 自建的节点，只接受该账号的设备", resp.User)
	}
	n.region, n.enabled, n.ticketKey, n.revoked, n.onlyUser = resp.Region, resp.Enabled, pub, revoked, resp.User
	started := n.started
	n.mu.Unlock()
	if changed && n.opts.OnRegion != nil {
		n.opts.OnRegion(resp.Region)
	}
	if len(revoked) > 0 {
		n.srv.KickWhere(func(id relay.Identity) bool {
			t, ok := revoked[id.Key]
			return ok && !id.Issued.After(t)
		})
	}
	// 监听端口在管理后台改了：重启后按新端口监听
	if started.URL != "" && needRestart(started, resp.Region) {
		n.restart(fmt.Sprintf("节点端口已改为 %s / STUN %d", resp.Region.URL, resp.Region.STUNPort))
	}
	if resp.Update != nil {
		n.maybeUpdate(resp.Update)
	}
	return nil
}

func needRestart(a, b protocol.RelayRegion) bool {
	pa, _ := Ports(a)
	pb, _ := Ports(b)
	ua, _ := url.Parse(a.URL)
	ub, _ := url.Parse(b.URL)
	return pa != pb || a.STUNPort != b.STUNPort || ua == nil || ub == nil || ua.Scheme != ub.Scheme
}

func (n *Node) restart(reason string) {
	if !n.restarting.CompareAndSwap(false, true) {
		return
	}
	n.logf("需要重启：%s", reason)
	if n.opts.Restart != nil {
		n.opts.Restart(reason)
	}
}

// ---------- 自动升级 ----------

func (n *Node) maybeUpdate(u *protocol.RelayUpdate) {
	if n.opts.Exe == "" || !update.Valid(n.opts.Version) || update.Compare(u.Version, n.opts.Version) <= 0 {
		return
	}
	n.mu.Lock()
	recent := time.Since(n.updateAt) < updateRetry
	n.mu.Unlock()
	if recent || !n.updating.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.updating.Store(false)
		n.mu.Lock()
		n.updateAt = time.Now()
		n.mu.Unlock()
		n.logf("开始升级到 %s", u.Version)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		err := n.install(ctx, u)
		n.mu.Lock()
		if err != nil {
			n.updateErr = err.Error()
		} else {
			n.updateErr = ""
		}
		n.mu.Unlock()
		if err != nil {
			n.logf("升级到 %s 失败: %v（%v 后重试）", u.Version, err, updateRetry)
			return
		}
		n.restart("已升级到 " + u.Version)
	}()
}

func (n *Node) install(ctx context.Context, u *protocol.RelayUpdate) error {
	dir, err := os.MkdirTemp(filepath.Dir(n.opts.Exe), ".meshrelay-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	info := &update.Info{Version: u.Version, URL: u.URL, FileName: "meshrelay", Size: u.Size, SHA256: u.SHA256}
	bin, err := update.Download(ctx, n.cfg.Server, info, dir)
	if err != nil {
		return err
	}
	if err := update.CheckBinary(ctx, bin, u.Version); err != nil {
		return err
	}
	return update.ReplaceFile(bin, n.opts.Exe)
}

// ---------- HTTP ----------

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
