package control

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
	"github.com/5ibug/meshnet/internal/update"
)

// 多中继：控制服务器内置的中继是区域 1；其他区域是独立部署的 meshrelay 节点。
//
// 管理员在后台添加节点（代号、名称、地址），得到一条一次性加入命令；在节点服务器上运行后，
// 节点用加入令牌换取长期凭据，之后定期发送心跳，取回区域配置、票据公钥和吊销列表。
// 客户端用控制服务器签发的票据连接节点，节点离线验证票据。

const (
	relayJoinTTL = 24 * time.Hour
	// 超过这么久没有心跳的节点不再下发给客户端（节点每 30 秒发一次心跳）。
	relayAliveTimeout = 90 * time.Second
	// 吊销记录保留时间：超过票据有效期后旧票据本来就失效了。
	revokeKeep = relay.TicketTTL + time.Hour
)

type relayNodeRec struct {
	ID          int       `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	Enabled     bool      `json:"enabled"`
	SecretHash  string    `json:"secret_hash,omitempty"`
	JoinHash    string    `json:"join_hash,omitempty"`
	JoinExpires time.Time `json:"join_expires,omitempty"`
	Hostname    string    `json:"hostname,omitempty"` // 加入时节点上报的主机名
	Created     time.Time `json:"created"`
	STUNPort    int       `json:"stun_port"` // 0 表示不提供 STUN
	// Owner 不为空时是用户在用户面板中添加的自建节点：只下发给该账号的设备，也只接受该账号的票据。
	Owner string `json:"owner,omitempty"`
}

// DefaultRelaySTUNPort 是新节点默认的 STUN 端口。
const DefaultRelaySTUNPort = 3478

// relayNodeState 是节点的运行状态（只在内存中）。
type relayNodeState struct {
	last    time.Time
	version string
	clients int
	addr    string
	stats   map[key.Public]relay.Stat
	offline bool // 已记录过"失去联系"事件

	arch      string
	tls       *protocol.RelayTLSStatus
	stunPort  int // 节点实际在监听的 STUN 端口
	stunErr   string
	updateErr string
}

// region 返回节点配置（下发给节点自己，不含证书指纹）。
func (n *relayNodeRec) region() protocol.RelayRegion {
	return protocol.RelayRegion{ID: n.ID, Code: n.Code, Name: n.Name, URL: n.URL, STUNPort: n.STUNPort}
}

// clientRegionLocked 返回下发给客户端的区域：带证书指纹，STUN 只在节点确实在监听时提供。
func (s *Server) clientRegionLocked(n *relayNodeRec) protocol.RelayRegion {
	r := n.region()
	r.STUNPort = 0
	if st := s.relayState[n.ID]; st != nil {
		if st.tls != nil {
			r.TLSPin = st.tls.Pin
		}
		if n.STUNPort > 0 && st.stunPort == n.STUNPort {
			r.STUNPort = n.STUNPort
		}
	}
	return r
}

func (s *Server) registerRelayNodes() {
	s.mux.HandleFunc("POST /api/relay-ticket", s.handleRelayTicket)
	s.mux.HandleFunc("POST /api/relay-node/join", s.handleRelayJoin)
	s.mux.HandleFunc("POST /api/relay-node/heartbeat", s.handleRelayHeartbeat)
	s.mux.HandleFunc("GET "+protocol.RelayProbePath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("GET /relay/install.sh", s.handleRelayInstallScript)
	s.mux.HandleFunc("GET /relay/download/{file}", s.handleRelayDownload)

	s.mux.HandleFunc("GET /admin/api/relays", s.requireAdmin(s.adminListRelays))
	s.mux.HandleFunc("POST /admin/api/relays", s.requireAdmin(s.adminCreateRelay))
	s.mux.HandleFunc("PATCH /admin/api/relays/{id}", s.requireAdmin(s.adminUpdateRelay))
	s.mux.HandleFunc("DELETE /admin/api/relays/{id}", s.requireAdmin(s.adminDeleteRelay))
	s.mux.HandleFunc("POST /admin/api/relays/{id}/join", s.requireAdmin(s.adminRelayJoinToken))
}

// initTicketKey 确保有票据签名密钥（首次启动时生成并保存）。
func (s *Server) initTicketKeyLocked() {
	if s.ticketKey != nil {
		return
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	s.ticketKey = priv
	s.saveLocked()
}

func (s *Server) ticketPublicKey() string {
	return base64.StdEncoding.EncodeToString(s.ticketKey.Public().(ed25519.PublicKey))
}

// ---------- 客户端：申请票据 ----------

func (s *Server) handleRelayTicket(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	d := s.deviceByTokenLocked(r)
	if d == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	now := time.Now()
	t := relay.Ticket{NodeKey: d.NodeKey, User: d.User, Issued: now.Unix(), Expires: now.Add(relay.TicketTTL).Unix()}
	tok := relay.SignTicket(s.ticketKey, t)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, protocol.RelayTicketResponse{Ticket: tok, Expires: time.Unix(t.Expires, 0)})
}

// kick 断开设备的所有中继连接：内置中继立即断开，独立节点在下次心跳时断开（票据同时作废）。
// 调用时不能持有 s.mu。
func (s *Server) kick(k key.Public, user string) {
	s.relay.Kick(k)
	s.mu.Lock()
	if s.revoked == nil {
		s.revoked = map[key.Public]time.Time{}
		s.revokedUser = map[key.Public]string{}
	}
	s.revoked[k] = time.Now()
	s.revokedUser[k] = user
	s.mu.Unlock()
}

// ---------- 节点：加入与心跳 ----------

func (s *Server) handleRelayJoin(w http.ResponseWriter, r *http.Request) {
	var req protocol.RelayJoinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.Token == "" {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	h := hashToken(req.Token)
	s.mu.Lock()
	defer s.mu.Unlock()
	var n *relayNodeRec
	for _, x := range s.relayNodes {
		if x.JoinHash != "" && subtle.ConstantTimeCompare([]byte(x.JoinHash), []byte(h)) == 1 {
			n = x
		}
	}
	if n == nil || time.Now().After(n.JoinExpires) {
		writeErr(w, http.StatusUnauthorized, "加入令牌无效或已过期，请在管理后台重新生成加入命令")
		return
	}
	secret := randHex(32)
	n.SecretHash, n.JoinHash, n.JoinExpires = hashToken(secret), "", time.Time{}
	n.Hostname = sanitizeHostname(req.Hostname)
	s.saveLocked()
	s.eventLocked("relay", "", fmt.Sprintf("中继节点 %s（%s）已加入，主机 %s，版本 %s", n.Name, n.Code, n.Hostname, req.Version))
	writeJSON(w, http.StatusOK, protocol.RelayJoinResponse{ID: n.ID, Secret: secret, Region: n.region()})
}

func sanitizeHostname(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 64 {
		h = h[:64]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, h)
}

// relayNodeByAuthLocked 校验 Authorization: Relay <ID>:<密钥>。
func (s *Server) relayNodeByAuthLocked(r *http.Request) *relayNodeRec {
	cred, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Relay ")
	if !ok {
		return nil
	}
	idStr, secret, ok := strings.Cut(cred, ":")
	id, err := strconv.Atoi(idStr)
	if !ok || err != nil || secret == "" {
		return nil
	}
	n := s.relayNodes[id]
	if n == nil || n.SecretHash == "" || subtle.ConstantTimeCompare([]byte(n.SecretHash), []byte(hashToken(secret))) != 1 {
		return nil
	}
	return n
}

func (s *Server) handleRelayHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req protocol.RelayHeartbeatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.relayNodeByAuthLocked(r)
	if n == nil {
		writeErr(w, http.StatusUnauthorized, "节点凭据无效（节点可能已被删除），请在管理后台重新生成加入命令")
		return
	}
	st := s.relayState[n.ID]
	if st == nil {
		st = &relayNodeState{}
		s.relayState[n.ID] = st
	}
	if st.last.IsZero() || time.Since(st.last) > relayAliveTimeout {
		s.eventLocked("relay", "", fmt.Sprintf("中继节点 %s 上线", n.Name))
	}
	if req.TLS != nil && st.tls != nil && st.tls.Pin != req.TLS.Pin {
		s.eventLocked("relay", "", fmt.Sprintf("中继节点 %s 的证书指纹变了（节点重装或换了私钥），已通知客户端", n.Name))
	}
	st.last, st.version, st.clients, st.offline = time.Now(), req.Version, req.Clients, false
	st.arch, st.stunPort, st.stunErr, st.updateErr = req.Arch, req.STUNPort, req.STUNError, req.UpdateError
	if req.TLS != nil {
		st.tls = req.TLS
	}
	st.addr = s.clientIP(r)
	st.stats = map[key.Public]relay.Stat{}
	for ks, v := range req.Stats {
		if k, err := key.ParsePublic(ks); err == nil {
			st.stats[k] = relay.Stat{BytesSent: v.Sent, BytesReceived: v.Received}
		}
	}
	s.checkRelaysLocked()

	resp := protocol.RelayHeartbeatResponse{Region: n.region(), Enabled: n.Enabled, TicketKey: s.ticketPublicKey(), User: n.Owner}
	resp.Update = s.relayUpdateFor(r, req.Version, req.Arch)
	cutoff := time.Now().Add(-revokeKeep)
	for k, t := range s.revoked {
		if t.Before(cutoff) {
			delete(s.revoked, k)
			delete(s.revokedUser, k)
			continue
		}
		// 用户自建的节点只接受本账号的票据，只需要（也只应该看到）本账号设备的吊销记录
		if n.Owner != "" && s.revokedUser[k] != n.Owner {
			continue
		}
		resp.Revoked = append(resp.Revoked, protocol.RelayRevocation{NodeKey: k, Time: t})
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------- 下发给客户端的中继列表 ----------

func (s *Server) relayAliveLocked(n *relayNodeRec) bool {
	st := s.relayState[n.ID]
	if !n.Enabled || n.URL == "" || st == nil || time.Since(st.last) >= relayAliveTimeout {
		return false
	}
	// HTTPS 节点要等上报了证书指纹，客户端才能校验
	return strings.HasPrefix(n.URL, "http://") || (st.tls != nil && st.tls.Pin != "")
}

// relayRegionsLocked 返回下发给某账号设备的中继区域（只有区域 1 时返回 nil，网络地图与旧版本保持一致）。
// 账号有在线的自建节点时只用自建节点，主服务器的内置中继始终保留作兜底；否则用管理员部署的公共节点。
func (s *Server) relayRegionsLocked(user string) []protocol.RelayRegion {
	var own, public []protocol.RelayRegion
	for _, n := range s.relayNodes {
		if !s.relayAliveLocked(n) {
			continue
		}
		switch n.Owner {
		case "":
			public = append(public, s.clientRegionLocked(n))
		case user:
			own = append(own, s.clientRegionLocked(n))
		}
	}
	out := public
	if len(own) > 0 {
		out = own
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return append([]protocol.RelayRegion{{ID: protocol.RelayRegionControl, Code: "main", Name: "主服务器"}}, out...)
}

// checkRelaysLocked 在可用节点集合变化时通知所有设备更新网络地图。
func (s *Server) checkRelaysLocked() {
	sig := ""
	ids := make([]int, 0, len(s.relayNodes))
	for id, n := range s.relayNodes {
		if s.relayAliveLocked(n) {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	for _, id := range ids {
		n := s.relayNodes[id]
		r := s.clientRegionLocked(n)
		sig += fmt.Sprintf("%d|%s|%s|%s|%s|%d|%s;", r.ID, r.Code, r.Name, r.URL, r.TLSPin, r.STUNPort, n.Owner)
	}
	if sig == s.relaySig {
		return
	}
	s.relaySig = sig
	for name := range s.users {
		s.bumpLocked(name)
	}
}

// relayWatch 定期检查节点心跳是否超时。
func (s *Server) relayWatch() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
		s.mu.Lock()
		for _, n := range s.relayNodes {
			if st := s.relayState[n.ID]; st != nil && !st.last.IsZero() && time.Since(st.last) > relayAliveTimeout && !st.offline {
				st.offline = true
				s.eventLocked("relay", "", fmt.Sprintf("中继节点 %s 失去联系", n.Name))
			}
		}
		s.checkRelaysLocked()
		s.mu.Unlock()
	}
}

// relayStatsLocked 合并内置中继与各节点上报的流量统计。
func (s *Server) relayStatsLocked() map[key.Public]relay.Stat {
	out := s.relay.Stats()
	for _, st := range s.relayState {
		for k, v := range st.stats {
			cur := out[k]
			cur.BytesSent += v.BytesSent
			cur.BytesReceived += v.BytesReceived
			out[k] = cur
		}
	}
	return out
}

// relayNameLocked 返回区域的显示名。
func (s *Server) relayNameLocked(id int) string {
	if n := s.relayNodes[id]; n != nil {
		return n.Name
	}
	return "主服务器"
}

// ---------- 管理后台 ----------

var relayCodeRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,15}$`)

type adminRelay struct {
	ID          int                `json:"id"`
	Code        string             `json:"code"`
	Name        string             `json:"name"`
	URL         string             `json:"url"`
	Builtin     bool               `json:"builtin,omitempty"`
	Owner       string             `json:"owner,omitempty"` // 用户自建节点的账号
	Enabled     bool               `json:"enabled"`
	Joined      bool               `json:"joined"`
	Online      bool               `json:"online"`
	LastSeen    time.Time          `json:"last_seen,omitzero"`
	Version     string             `json:"version,omitempty"`
	Addr        string             `json:"addr,omitempty"`
	Hostname    string             `json:"hostname,omitempty"`
	Clients     int                `json:"clients"`
	HomeDevices int                `json:"home_devices"` // 以它为常驻中继的在线设备数
	Bytes       uint64             `json:"bytes"`        // 累计转发字节数（节点进程启动以来）
	JoinExpires time.Time          `json:"join_expires,omitzero"`
	Latency     map[string]float64 `json:"latency,omitempty"` // 各设备到它的延迟（毫秒），按设备名

	Port          int                      `json:"port,omitempty"` // 中继 TCP 端口（来自地址）
	STUNPort      int                      `json:"stun_port"`      // 配置的 STUN 端口，0 表示不提供
	STUNListening bool                     `json:"stun_listening"` // 节点确实在监听 STUN 端口
	STUNError     string                   `json:"stun_error,omitempty"`
	Arch          string                   `json:"arch,omitempty"`
	TLS           *protocol.RelayTLSStatus `json:"tls,omitempty"`
	UpdateTo      string                   `json:"update_to,omitempty"` // 节点将自动升级到的版本
	UpdateError   string                   `json:"update_error,omitempty"`
}

func (s *Server) adminRelaysLocked() []adminRelay {
	homes := map[int]int{}
	latency := map[int]map[string]float64{}
	for k, rep := range s.reports {
		if !s.online[k] {
			continue
		}
		h := rep.HomeRelay
		if s.relayNodes[h] == nil {
			h = protocol.RelayRegionControl
		}
		homes[h]++
		if d := s.devices[k]; d != nil {
			for id, ms := range rep.RelayLatency {
				if latency[id] == nil {
					latency[id] = map[string]float64{}
				}
				latency[id][d.User+"/"+d.Name] = ms
			}
		}
	}
	var builtinBytes uint64
	for _, st := range s.relay.Stats() {
		builtinBytes += st.BytesSent
	}
	out := []adminRelay{{
		ID: protocol.RelayRegionControl, Code: "main", Name: "主服务器", Builtin: true, Enabled: true, Joined: true, Online: true,
		Clients: s.relay.Clients(), HomeDevices: homes[protocol.RelayRegionControl], Bytes: builtinBytes,
		Latency: latency[protocol.RelayRegionControl],
	}}
	ids := make([]int, 0, len(s.relayNodes))
	for id := range s.relayNodes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		n := s.relayNodes[id]
		ar := adminRelay{ID: n.ID, Code: n.Code, Name: n.Name, URL: n.URL, Enabled: n.Enabled, Joined: n.SecretHash != "", Owner: n.Owner,
			Hostname: n.Hostname, HomeDevices: homes[n.ID], Latency: latency[n.ID], STUNPort: n.STUNPort}
		ar.Port, _ = relayURLPort(n.URL)
		if n.JoinHash != "" && time.Now().Before(n.JoinExpires) {
			ar.JoinExpires = n.JoinExpires
		}
		if st := s.relayState[n.ID]; st != nil {
			ar.LastSeen, ar.Version, ar.Addr, ar.Clients = st.last, st.version, st.addr, st.clients
			ar.Online = time.Since(st.last) < relayAliveTimeout
			ar.Arch, ar.TLS, ar.STUNError, ar.UpdateError = st.arch, st.tls, st.stunErr, st.updateErr
			ar.STUNListening = n.STUNPort > 0 && st.stunPort == n.STUNPort
			if v := s.opts.Version; update.Valid(v) && update.Valid(st.version) && update.Compare(v, st.version) > 0 && s.relayBinInfo(st.arch) != nil {
				ar.UpdateTo = v
			}
			for _, v := range st.stats {
				ar.Bytes += v.BytesSent
			}
		}
		out = append(out, ar)
	}
	return out
}

func (s *Server) adminListRelays(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"relays":  s.adminRelaysLocked(),
		"bin_ok":  s.relayBinariesOK(),
		"bin_dir": s.relayBinDir(),
	})
}

type relayInput struct {
	Code     *string `json:"code"`
	Name     *string `json:"name"`
	URL      *string `json:"url"`
	STUNPort *int    `json:"stun_port"`
	Enabled  *bool   `json:"enabled"`
}

// relayURLPort 返回节点地址中的 TCP 端口（未写端口时 https 为 443、http 为 80）。
func relayURLPort(raw string) (int, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, err
	}
	if p := u.Port(); p != "" {
		return strconv.Atoi(p)
	}
	if u.Scheme == "http" {
		return 80, nil
	}
	return 443, nil
}

// validate 规范化并校验输入，返回错误提示。
func (in *relayInput) validate() string {
	if in.Code != nil {
		*in.Code = strings.ToLower(strings.TrimSpace(*in.Code))
		if !relayCodeRe.MatchString(*in.Code) || *in.Code == "main" {
			return "代号只能用小写字母、数字和连字符，以字母开头，最多 16 个字符（如 hk、sg、us-west）"
		}
	}
	if in.Name != nil {
		*in.Name = strings.TrimSpace(*in.Name)
		if *in.Name == "" || len([]rune(*in.Name)) > 32 {
			return "名称不能为空，最多 32 个字符"
		}
	}
	if in.URL != nil {
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(*in.URL), "/"))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
			return "地址格式错误，应为 https://域名:端口（如 https://hk.mesh.example.com:8443），也可以用 IP"
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				return "端口应在 1~65535 之间"
			}
		}
		u.Host = strings.ToLower(u.Host)
		*in.URL = u.String()
	}
	if in.STUNPort != nil && (*in.STUNPort < 0 || *in.STUNPort > 65535) {
		return "STUN 端口应在 1~65535 之间（填 0 不提供 STUN）"
	}
	return ""
}

func (s *Server) adminCreateRelay(w http.ResponseWriter, r *http.Request, admin string) {
	var in relayInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.Code == nil || in.Name == nil || in.URL == nil {
		writeErr(w, http.StatusBadRequest, "请填写代号、名称和地址")
		return
	}
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg := s.relayConflictLocked(0, in.Code, in.URL); msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	id := s.nextRelayIDLocked()
	n := &relayNodeRec{ID: id, Code: *in.Code, Name: *in.Name, URL: *in.URL, Enabled: true, Created: time.Now(), STUNPort: DefaultRelaySTUNPort}
	if in.STUNPort != nil {
		n.STUNPort = *in.STUNPort
	}
	if in.Enabled != nil {
		n.Enabled = *in.Enabled
	}
	token := s.newJoinTokenLocked(n)
	s.relayNodes[id] = n
	s.saveLocked()
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 添加了中继节点 %s（%s）", admin, n.Name, n.URL))
	writeJSON(w, http.StatusOK, s.joinInfoLocked(r, n, token))
}

func (s *Server) relayConflictLocked(self int, code, u *string) string {
	for _, x := range s.relayNodes {
		if x.ID == self {
			continue
		}
		if code != nil && x.Code == *code {
			if x.Owner != "" {
				return "代号已被用户自建的节点使用"
			}
			return "代号已被节点 " + x.Name + " 使用"
		}
		if u != nil && x.URL == *u {
			if x.Owner != "" {
				return "这个地址已经被其他节点使用"
			}
			return "地址已被节点 " + x.Name + " 使用"
		}
	}
	return ""
}

// nextRelayIDLocked 返回新节点的 ID。
func (s *Server) nextRelayIDLocked() int {
	id := protocol.RelayRegionControl + 1
	for x := range s.relayNodes {
		if x >= id {
			id = x + 1
		}
	}
	return id
}

func (s *Server) newJoinTokenLocked(n *relayNodeRec) string {
	token := randHex(32)
	n.JoinHash, n.JoinExpires = hashToken(token), time.Now().Add(relayJoinTTL)
	return token
}

type relayJoinInfo struct {
	Relay   adminRelay `json:"relay"`
	Token   string     `json:"token"`
	Command string     `json:"command"`
	Expires time.Time  `json:"expires"`
}

func (s *Server) joinInfoLocked(r *http.Request, n *relayNodeRec, token string) relayJoinInfo {
	cmd := s.joinCommand(r, token)
	var ar adminRelay
	for _, x := range s.adminRelaysLocked() {
		if x.ID == n.ID {
			ar = x
		}
	}
	return relayJoinInfo{Relay: ar, Token: token, Command: cmd, Expires: n.JoinExpires}
}

func (s *Server) joinCommand(r *http.Request, token string) string {
	return fmt.Sprintf("curl -fsSL %s/relay/install.sh | sudo bash -s -- --join %s", s.baseURL(r), token)
}

func (s *Server) relayByPathLocked(w http.ResponseWriter, r *http.Request) *relayNodeRec {
	id, _ := strconv.Atoi(r.PathValue("id"))
	n := s.relayNodes[id]
	if n == nil {
		writeErr(w, http.StatusNotFound, "中继节点不存在")
	}
	return n
}

func (s *Server) adminUpdateRelay(w http.ResponseWriter, r *http.Request, admin string) {
	var in relayInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.relayByPathLocked(w, r)
	if n == nil {
		return
	}
	if msg := s.relayConflictLocked(n.ID, in.Code, in.URL); msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	var changes []string
	if in.Code != nil && *in.Code != n.Code {
		n.Code = *in.Code
		changes = append(changes, "代号改为 "+n.Code)
	}
	if in.Name != nil && *in.Name != n.Name {
		changes = append(changes, "名称改为 "+*in.Name)
		n.Name = *in.Name
	}
	if in.URL != nil && *in.URL != n.URL {
		n.URL = *in.URL
		changes = append(changes, "地址改为 "+n.URL)
	}
	if in.STUNPort != nil && *in.STUNPort != n.STUNPort {
		n.STUNPort = *in.STUNPort
		if n.STUNPort == 0 {
			changes = append(changes, "不再提供 STUN")
		} else {
			changes = append(changes, fmt.Sprintf("STUN 端口改为 %d", n.STUNPort))
		}
	}
	if in.Enabled != nil && *in.Enabled != n.Enabled {
		n.Enabled = *in.Enabled
		if n.Enabled {
			changes = append(changes, "启用")
		} else {
			changes = append(changes, "停用")
		}
	}
	if len(changes) > 0 {
		s.saveLocked()
		s.checkRelaysLocked()
		s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 修改了中继节点 %s：%s", admin, n.Name, strings.Join(changes, "，")))
	}
	for _, x := range s.adminRelaysLocked() {
		if x.ID == n.ID {
			writeJSON(w, http.StatusOK, x)
		}
	}
}

func (s *Server) adminDeleteRelay(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.relayByPathLocked(w, r)
	if n == nil {
		return
	}
	delete(s.relayNodes, n.ID)
	delete(s.relayState, n.ID)
	s.saveLocked()
	s.checkRelaysLocked()
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 删除了中继节点 %s", admin, n.Name))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminRelayJoinToken(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.relayByPathLocked(w, r)
	if n == nil {
		return
	}
	token := s.newJoinTokenLocked(n)
	s.saveLocked()
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 为中继节点 %s 生成了加入命令", admin, n.Name))
	writeJSON(w, http.StatusOK, s.joinInfoLocked(r, n, token))
}

// ---------- 节点安装脚本与程序下载 ----------

//go:embed relay-install.sh
var relayInstallScript string

func (s *Server) handleRelayInstallScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	script := strings.ReplaceAll(relayInstallScript, "__MESHNET_SERVER__", s.baseURL(r))
	w.Write([]byte(script))
}

var relayBinRe = regexp.MustCompile(`^meshrelay-linux-(amd64|arm64)(\.sha256)?$`)

func (s *Server) relayBinDir() string {
	if s.opts.RelayBinDir != "" {
		return s.opts.RelayBinDir
	}
	return "/usr/local/share/meshnet"
}

// relayBin 是下载目录中某个架构的节点程序（大小与校验值按修改时间缓存）。
type relayBin struct {
	mod    time.Time
	size   int64
	sha256 string
}

// relayBinInfo 返回某个架构的节点程序信息，没有时返回 nil。
func (s *Server) relayBinInfo(arch string) *relayBin {
	if arch != "amd64" && arch != "arm64" {
		return nil
	}
	p := filepath.Join(s.relayBinDir(), "meshrelay-linux-"+arch)
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	s.binMu.Lock()
	defer s.binMu.Unlock()
	if b := s.binCache[arch]; b != nil && b.mod.Equal(fi.ModTime()) && b.size == fi.Size() {
		return b
	}
	sum, err := fileSHA256(p)
	if err != nil {
		return nil
	}
	if s.binCache == nil {
		s.binCache = map[string]*relayBin{}
	}
	b := &relayBin{mod: fi.ModTime(), size: fi.Size(), sha256: sum}
	s.binCache[arch] = b
	return b
}

// relayUpdateFor 在节点版本比服务端旧时返回升级信息（节点程序与服务端来自同一个安装包，版本号相同）。
func (s *Server) relayUpdateFor(r *http.Request, nodeVersion, arch string) *protocol.RelayUpdate {
	v := s.opts.Version
	if !update.Valid(v) || !update.Valid(nodeVersion) || update.Compare(v, nodeVersion) <= 0 {
		return nil
	}
	b := s.relayBinInfo(arch)
	if b == nil {
		return nil
	}
	return &protocol.RelayUpdate{Version: v, URL: s.baseURL(r) + "/relay/download/meshrelay-linux-" + arch, Size: b.size, SHA256: b.sha256}
}

// relayBinariesOK 报告节点程序是否已放到下载目录（管理后台据此提示）。
func (s *Server) relayBinariesOK() bool {
	return s.relayBinInfo("amd64") != nil || s.relayBinInfo("arm64") != nil
}

func (s *Server) handleRelayDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	m := relayBinRe.FindStringSubmatch(name)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	bin := filepath.Join(s.relayBinDir(), "meshrelay-linux-"+m[1])
	if m[2] != "" {
		b := s.relayBinInfo(m[1])
		if b == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%s  meshrelay-linux-%s\n", b.sha256, m[1])
		return
	}
	f, err := os.Open(bin)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+name)
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
