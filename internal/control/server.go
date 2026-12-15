// Package control 实现控制面：账号、设备注册、虚拟 IP 分配、网络地图下发。
// 运行时数据保存在内存中，修改后写入 SQLite 数据库（见 store.go）。
package control

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
)

type Options struct {
	// DataPath 是 SQLite 数据库文件路径；为空时不持久化（用于测试）。
	// 兼容旧版本：以 .json 结尾时使用同目录下同名的 .db 文件；数据库为空且旧 JSON 文件存在时自动导入。
	DataPath string
	// Prefix 是虚拟网段，每个账号是独立网络。
	Prefix netip.Prefix
	// AllowSignup 为 true 时，任何人都可以在用户面板（/user/）注册账号。客户端不能注册，只能登录。
	// 仅作为初始值：管理后台修改后保存在数据文件中，以数据文件为准。
	AllowSignup bool
	// Admins 中的账号在启动时被设为管理员（可登录管理后台）。
	Admins []string
	// PublicURL 是用户访问本服务的地址（如 https://mesh.example.com）。经 CDN 回源且 CDN 不传
	// X-Forwarded-Proto 时必须设置，否则生成的网址会是 http://，会话 Cookie 也不会带 Secure。
	PublicURL string
	// ReleaseDir 保存管理后台上传的安装包；为空时用数据文件所在目录下的 releases/。
	ReleaseDir string
	// RelayBinDir 存放供中继节点下载的 meshrelay-linux-{amd64,arm64}，默认 /usr/local/share/meshnet。
	RelayBinDir string
	// Version 是服务端版本号（与同一安装包中的 meshrelay 相同）；中继节点比它旧时自动升级。
	Version string
	Logf    func(format string, args ...any)
}

type userRec struct {
	Name         string    `json:"name"`
	PasswordHash []byte    `json:"password_hash"`
	Admin        bool      `json:"admin,omitempty"`
	Disabled     bool      `json:"disabled,omitempty"`
	Created      time.Time `json:"created,omitempty"`
}

type deviceRec struct {
	ID        string     `json:"id"`
	User      string     `json:"user"`
	Name      string     `json:"name"`
	OS        string     `json:"os"`
	NodeKey   key.Public `json:"node_key"`
	IP        netip.Addr `json:"ip"`
	TokenHash string     `json:"token_hash"`
	Created   time.Time  `json:"created"`
	LastSeen  time.Time  `json:"last_seen"`
	// Routes 是设备申请转发的局域网网段（子网路由），ApprovedRoutes 是账号主人已批准的部分。
	Routes         []netip.Prefix `json:"routes,omitempty"`
	ApprovedRoutes []netip.Prefix `json:"approved_routes,omitempty"`
	// Version 是设备最近一次上报的客户端版本号。
	Version string `json:"version,omitempty"`
}

type persisted struct {
	Users      []*userRec      `json:"users"`
	Devices    []*deviceRec    `json:"devices"`
	Settings   *settings       `json:"settings,omitempty"`
	Releases   []*releaseRec   `json:"releases,omitempty"`
	RelayNodes []*relayNodeRec `json:"relay_nodes,omitempty"`
}

// settings 是可在管理后台修改的服务端设置。
type settings struct {
	AllowSignup *bool `json:"allow_signup,omitempty"`
	// TicketKey 是签发中继票据的 Ed25519 私钥种子（base64），首次启动时生成。
	TicketKey string `json:"ticket_key,omitempty"`
}

// Event 是一条操作记录，在管理后台的概览中显示（只保存在内存中）。
type Event struct {
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	User string    `json:"user,omitempty"`
	Text string    `json:"text"`
}

const maxEvents = 200

type Server struct {
	opts  Options
	logf  func(string, ...any)
	db    *store // 为 nil 时不持久化
	relay *relay.Server
	mux   *http.ServeMux

	mu       sync.Mutex
	users    map[string]*userRec
	devices  map[key.Public]*deviceRec
	byToken  map[string]*deviceRec // sha256(token) -> device
	online   map[key.Public]bool
	sessions map[key.Public]string    // 在线设备的客户端会话 ID
	versions map[string]int64         // user -> 网络版本号
	notify   map[string]chan struct{} // user -> 变化通知（关闭即广播）

	allowSignup bool
	events      []Event
	admin       adminState
	user        userState
	reports     map[key.Public]*deviceReport // 客户端上报的连接状态
	releases    map[string]*releaseRec       // 版本号 -> 发布记录

	// 多中继（见 relaynodes.go）
	relayNodes map[int]*relayNodeRec
	relayState map[int]*relayNodeState
	relaySig   string // 当前下发的中继列表摘要，变化时通知所有设备
	ticketKey  ed25519.PrivateKey
	revoked    map[key.Public]time.Time
	binMu      sync.Mutex
	binCache   map[string]*relayBin
	stop       chan struct{}
	stopOnce   sync.Once
}

func New(opts Options) (*Server, error) {
	if !opts.Prefix.IsValid() {
		opts.Prefix = netip.MustParsePrefix("10.88.0.0/16")
	}
	if !opts.Prefix.Addr().Is4() || opts.Prefix.Bits() > 30 {
		return nil, fmt.Errorf("虚拟网段必须是 IPv4 且不小于 /30: %v", opts.Prefix)
	}
	opts.Prefix = opts.Prefix.Masked()
	opts.PublicURL = strings.TrimRight(opts.PublicURL, "/")
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	s := &Server{
		opts:     opts,
		logf:     opts.Logf,
		users:    map[string]*userRec{},
		devices:  map[key.Public]*deviceRec{},
		byToken:  map[string]*deviceRec{},
		online:   map[key.Public]bool{},
		sessions: map[key.Public]string{},
		versions: map[string]int64{},
		notify:   map[string]chan struct{}{},
		releases: map[string]*releaseRec{},

		relayNodes: map[int]*relayNodeRec{},
		relayState: map[int]*relayNodeState{},
		stop:       make(chan struct{}),
	}
	s.allowSignup = opts.AllowSignup
	if err := s.load(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.initTicketKeyLocked()
	s.mu.Unlock()
	for _, name := range opts.Admins {
		name = strings.ToLower(strings.TrimSpace(name))
		if u := s.users[name]; u != nil && !u.Admin {
			u.Admin = true
			s.logf("已将账号 %s 设为管理员", name)
			s.saveLocked()
		}
	}
	s.relay = &relay.Server{
		Auth:         s.authRelay,
		OnConnect:    func(k key.Public, session string) { s.setOnline(k, true, session) },
		OnDisconnect: func(k key.Public) { s.setOnline(k, false, "") },
		Logf:         s.logf,
	}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("POST /api/register", s.handleRegister)
	s.mux.HandleFunc("GET /api/netmap", s.handleNetMap)
	s.mux.HandleFunc("DELETE /api/device", s.handleDeleteDevice)
	s.mux.HandleFunc("POST /api/report", s.handleReport)
	s.registerAdmin()
	s.registerUser()
	s.registerReleases()
	s.registerHome()
	s.registerRelayNodes()
	s.mux.Handle("GET /relay", s.relay)
	go s.relayWatch()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 所有接口都是动态内容，禁止 CDN / 代理缓存
	w.Header().Set("Cache-Control", "no-store")
	s.mux.ServeHTTP(w, r)
}

// ---------- 注册 / 登录 ----------

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req protocol.RegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if req.User == "" || req.Password == "" || req.NodeKey.IsZero() {
		writeErr(w, http.StatusBadRequest, "缺少用户名、密码或设备公钥")
		return
	}
	// 客户端只能登录已有账号；注册在网页上进行
	u, code, msg := s.verifyPassword(req.User, req.Password)
	if u == nil {
		if code == http.StatusUnauthorized {
			msg += "。还没有账号请先在网页上注册：" + s.baseURL(r) + "/user/"
		}
		writeErr(w, code, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	resp, code, msg := s.loginDeviceLocked(u.Name, req.NodeKey, req.Hostname, req.OS, "密码")
	if resp == nil {
		writeErr(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// CreateUser 直接创建账号（供命令行工具和测试使用）。
func (s *Server) CreateUser(name, password string, admin bool) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if !validUserName(name) {
		return fmt.Errorf("用户名无效: %q", name)
	}
	if len(password) < 6 {
		return fmt.Errorf("密码至少 6 位")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[name] != nil {
		return fmt.Errorf("用户名已存在: %s", name)
	}
	s.users[name] = &userRec{Name: name, PasswordHash: hash, Admin: admin, Created: time.Now()}
	s.saveLocked()
	return nil
}

// verifyPassword 校验账号密码，连续失败 5 次锁定 5 分钟（客户端、用户面板、管理后台共用）。
// 成功返回账号；失败返回 nil 与 HTTP 状态码、提示语。
func (s *Server) verifyPassword(name, password string) (*userRec, int, string) {
	name = strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	if s.admin.fails == nil {
		s.admin.fails = map[string]*loginFail{}
	}
	if f := s.admin.fails[name]; f != nil && time.Now().Before(f.until) {
		left := time.Until(f.until).Round(time.Second)
		s.mu.Unlock()
		return nil, http.StatusTooManyRequests, fmt.Sprintf("密码错误次数过多，请 %v 后再试", left)
	}
	u := s.users[name]
	hash := dummyHash // 用户不存在时也比较一次，避免通过响应时间判断账号是否存在
	if u != nil {
		hash = u.PasswordHash
	}
	s.mu.Unlock()

	ok := bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil && u != nil

	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok {
		f := s.admin.fails[name]
		if f == nil {
			f = &loginFail{}
			s.admin.fails[name] = f
		}
		f.count++
		if f.count >= maxLoginFails {
			f.count = 0
			f.until = time.Now().Add(loginLockTime)
			s.eventLocked("user", name, "密码错误次数过多，已锁定 5 分钟")
		}
		return nil, http.StatusUnauthorized, "用户名或密码错误"
	}
	delete(s.admin.fails, name)
	if u.Disabled {
		return nil, http.StatusForbidden, "账号已停用，请联系管理员"
	}
	return u, 0, ""
}

// loginDeviceLocked 让设备以某个账号登录（首次登录时分配虚拟 IP），返回新的设备令牌。
// 同一设备密钥重新登录时保留原虚拟 IP，旧令牌作废。via 用于记录登录方式。
func (s *Server) loginDeviceLocked(user string, nodeKey key.Public, hostname, osName, via string) (*protocol.RegisterResponse, int, string) {
	d := s.devices[nodeKey]
	if d != nil && d.User != user {
		return nil, http.StatusForbidden, "该设备密钥已属于其他账号"
	}
	if d == nil {
		ip, ok := s.allocIPLocked(user)
		if !ok {
			return nil, http.StatusServiceUnavailable, "虚拟 IP 已分配完"
		}
		d = &deviceRec{ID: randHex(8), User: user, NodeKey: nodeKey, IP: ip, Created: time.Now()}
		s.devices[d.NodeKey] = d
	} else if d.TokenHash != "" {
		delete(s.byToken, d.TokenHash)
	}
	token := randHex(32)
	d.Name = s.uniqueNameLocked(user, sanitizeName(hostname), d)
	d.OS = osName
	d.LastSeen = time.Now()
	d.TokenHash = hashToken(token)
	s.byToken[d.TokenHash] = d
	s.bumpLocked(user)
	s.saveLocked()
	s.eventLocked("device", d.User, fmt.Sprintf("设备 %s 登录（%s），虚拟 IP %v", d.Name, via, d.IP))
	return &protocol.RegisterResponse{Token: token, User: user, Self: s.nodeLocked(d)}, 0, ""
}

// baseURL 返回用户访问本服务时使用的地址：优先用配置的 PublicURL，否则按请求推断。
func (s *Server) baseURL(r *http.Request) string {
	if s.opts.PublicURL != "" {
		return s.opts.PublicURL
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// secureCookie 判断会话 Cookie 是否应带 Secure（用户经 HTTPS 访问）。
func (s *Server) secureCookie(r *http.Request) bool {
	return isHTTPS(r) || strings.HasPrefix(s.opts.PublicURL, "https://")
}

// ---------- 网络地图（长轮询） ----------

// 长轮询最长挂起时间。经过 CDN 时要小于 CDN 的回源读超时（通常 30~60 秒）。
const longPollTimeout = 25 * time.Second

func (s *Server) handleNetMap(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	timer := time.NewTimer(longPollTimeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		d := s.deviceByTokenLocked(r)
		if d == nil {
			s.mu.Unlock()
			writeErr(w, http.StatusUnauthorized, "登录已失效")
			return
		}
		d.LastSeen = time.Now()
		ver := s.versionLocked(d.User)
		if ver != since {
			nm := s.netMapLocked(d)
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, nm)
			return
		}
		ch := s.notifyChanLocked(d.User)
		s.mu.Unlock()

		select {
		case <-ch:
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent) // 无变化，客户端重新发起
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) netMapLocked(self *deviceRec) *protocol.NetMap {
	nm := &protocol.NetMap{
		Version: s.versionLocked(self.User),
		Prefix:  s.opts.Prefix,
		Self:    s.nodeLocked(self),
		Relays:  s.relayRegionsLocked(),
	}
	for _, d := range s.devices {
		if d.User == self.User && d != self {
			nm.Peers = append(nm.Peers, s.nodeLocked(d))
		}
	}
	sort.Slice(nm.Peers, func(i, j int) bool { return nm.Peers[i].IP.Less(nm.Peers[j].IP) })
	return nm
}

func (s *Server) nodeLocked(d *deviceRec) protocol.Node {
	n := protocol.Node{
		ID:       d.ID,
		Name:     d.Name,
		OS:       d.OS,
		NodeKey:  d.NodeKey,
		IP:       d.IP,
		Online:   s.online[d.NodeKey],
		LastSeen: d.LastSeen,
		Session:  s.sessions[d.NodeKey],
		Routes:   effectiveRoutes(d),
	}
	if s.online[d.NodeKey] {
		if rep := s.reports[d.NodeKey]; rep != nil {
			n.Endpoints = rep.Endpoints
			if rn := s.relayNodes[rep.HomeRelay]; rn != nil && s.relayAliveLocked(rn) {
				n.HomeRelay = rep.HomeRelay
			}
		}
	}
	return n
}

// ---------- 注销设备 ----------

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	d := s.deviceByTokenLocked(r)
	if d == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	s.removeDeviceLocked(d)
	s.eventLocked("device", d.User, fmt.Sprintf("设备 %s 退出登录", d.Name))
	s.saveLocked()
	s.mu.Unlock()
	s.kick(d.NodeKey)
	w.WriteHeader(http.StatusNoContent)
}

// removeDeviceLocked 从内存中移除设备并通知同账号的其他设备（调用方负责保存和断开中继）。
func (s *Server) removeDeviceLocked(d *deviceRec) {
	delete(s.devices, d.NodeKey)
	delete(s.byToken, d.TokenHash)
	delete(s.online, d.NodeKey)
	delete(s.sessions, d.NodeKey)
	delete(s.reports, d.NodeKey)
	s.bumpLocked(d.User)
}

// ---------- 中继回调 ----------

func (s *Server) authRelay(token string) (relay.Identity, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.byToken[hashToken(token)]
	if d == nil || s.userDisabledLocked(d.User) {
		return relay.Identity{}, false
	}
	return relay.Identity{Key: d.NodeKey, User: d.User}, true
}

func (s *Server) setOnline(k key.Public, on bool, session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.devices[k]
	if d == nil || (s.online[k] == on && s.sessions[k] == session) {
		return
	}
	if on {
		if !s.online[k] {
			s.eventLocked("online", d.User, fmt.Sprintf("设备 %s 上线", d.Name))
		}
		s.online[k] = true
		s.sessions[k] = session
	} else {
		s.eventLocked("offline", d.User, fmt.Sprintf("设备 %s 离线", d.Name))
		delete(s.online, k)
		delete(s.sessions, k)
		delete(s.reports, k)
	}
	d.LastSeen = time.Now()
	s.bumpLocked(d.User)
}

// ---------- 内部工具 ----------

func (s *Server) deviceByTokenLocked(r *http.Request) *deviceRec {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return nil
	}
	d := s.byToken[hashToken(tok)]
	if d == nil || s.userDisabledLocked(d.User) {
		return nil
	}
	return d
}

func (s *Server) userDisabledLocked(name string) bool {
	u := s.users[name]
	return u == nil || u.Disabled
}

// eventLocked 记录一条操作事件，同时写入日志。
func (s *Server) eventLocked(kind, user, text string) {
	if user != "" {
		s.logf("[%s] %s", user, text)
	} else {
		s.logf("%s", text)
	}
	s.events = append(s.events, Event{Time: time.Now(), Kind: kind, User: user, Text: text})
	if len(s.events) > maxEvents {
		s.events = append([]Event(nil), s.events[len(s.events)-maxEvents:]...)
	}
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), v) {
			return true
		}
	}
	return false
}

func (s *Server) versionLocked(user string) int64 {
	v, ok := s.versions[user]
	if !ok {
		// 用启动时间做初始值：服务器重启后版本号必然与客户端手里的不同，客户端会立即拿到最新地图。
		v = time.Now().UnixNano()
		s.versions[user] = v
	}
	return v
}

func (s *Server) notifyChanLocked(user string) chan struct{} {
	ch := s.notify[user]
	if ch == nil {
		ch = make(chan struct{})
		s.notify[user] = ch
	}
	return ch
}

// bumpLocked 标记某账号网络发生变化，唤醒所有正在长轮询的设备。
func (s *Server) bumpLocked(user string) {
	s.versions[user] = s.versionLocked(user) + 1
	if ch := s.notify[user]; ch != nil {
		close(ch)
		delete(s.notify, user)
	}
}

func (s *Server) allocIPLocked(user string) (netip.Addr, bool) {
	used := map[netip.Addr]bool{}
	for _, d := range s.devices {
		if d.User == user {
			used[d.IP] = true
		}
	}
	p := s.opts.Prefix
	dns := protocol.MagicDNSIP(p)
	for ip := p.Addr().Next(); p.Contains(ip); ip = ip.Next() {
		if !p.Contains(ip.Next()) { // 跳过广播地址
			break
		}
		if !used[ip] && ip != dns {
			return ip, true
		}
	}
	return netip.Addr{}, false
}

func (s *Server) uniqueNameLocked(user, base string, self *deviceRec) string {
	taken := func(n string) bool {
		for _, d := range s.devices {
			if d != self && d.User == user && d.Name == n {
				return true
			}
		}
		return false
	}
	name := base
	for i := 2; taken(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// sanitizeName 规范化设备名：保留各国文字（含中文）、数字，空白和下划线转为连字符，最多 32 个字符。
func sanitizeName(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h, _, _ = strings.Cut(h, ".")
	var b strings.Builder
	n := 0
	for _, r := range h {
		if n >= 32 {
			break
		}
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(r)
		case r == '-' || r == '_' || unicode.IsSpace(r):
			b.WriteByte('-')
		default:
			continue
		}
		n++
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "device"
	}
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, protocol.ErrorResponse{Error: msg})
}

// ---------- 持久化 ----------

func (s *Server) load() error {
	if s.opts.DataPath == "" {
		return nil
	}
	path := dbPath(s.opts.DataPath)
	st, err := openStore(path)
	if err != nil {
		return err
	}
	s.db = st
	empty, err := st.isEmpty()
	if err != nil {
		return err
	}
	var p *persisted
	if empty {
		// 首次使用数据库：导入旧版本的 JSON 数据文件（保留原文件，方便回退到旧版本）
		legacy := legacyJSONPath(s.opts.DataPath)
		if p, err = readLegacyJSON(legacy); err != nil {
			return err
		}
		if p != nil {
			s.apply(p)
			s.mu.Lock()
			err := s.saveErrLocked()
			s.mu.Unlock()
			if err != nil {
				return fmt.Errorf("导入旧数据文件失败: %w", err)
			}
			s.logf("已从 %s 导入 %d 个账号、%d 台设备、%d 个版本到 %s", legacy, len(p.Users), len(p.Devices), len(p.Releases), path)
			return nil
		}
	}
	if p, err = st.load(); err != nil {
		return fmt.Errorf("读取数据库 %s 失败: %w", path, err)
	}
	s.apply(p)
	s.logf("已加载 %d 个账号、%d 台设备（%s）", len(p.Users), len(p.Devices), path)
	return nil
}

// apply 把读到的数据放入内存。
func (s *Server) apply(p *persisted) {
	for _, u := range p.Users {
		s.users[u.Name] = u
	}
	if p.Settings != nil && p.Settings.AllowSignup != nil {
		s.allowSignup = *p.Settings.AllowSignup
	}
	if p.Settings != nil && p.Settings.TicketKey != "" {
		if seed, err := base64.StdEncoding.DecodeString(p.Settings.TicketKey); err == nil && len(seed) == ed25519.SeedSize {
			s.ticketKey = ed25519.NewKeyFromSeed(seed)
		} else {
			s.logf("中继票据密钥格式错误，将重新生成（独立中继节点会在下次心跳时更新）")
		}
	}
	for _, n := range p.RelayNodes {
		s.relayNodes[n.ID] = n
	}
	for _, r := range p.Releases {
		if r.Files == nil {
			r.Files = []*releaseFile{}
		}
		s.releases[r.Version] = r
	}
	for _, d := range p.Devices {
		s.devices[d.NodeKey] = d
		if d.TokenHash != "" {
			s.byToken[d.TokenHash] = d
		}
	}
}

// saveLocked 把内存中的数据写入数据库（只写变化的行）。失败只记日志，下次保存时会重试。
func (s *Server) saveLocked() {
	if err := s.saveErrLocked(); err != nil {
		s.logf("保存失败: %v", err)
	}
}

func (s *Server) saveErrLocked() error {
	if s.db == nil {
		return nil
	}
	allow := s.allowSignup
	p := &persisted{Settings: &settings{AllowSignup: &allow}}
	if s.ticketKey != nil {
		p.Settings.TicketKey = base64.StdEncoding.EncodeToString(s.ticketKey.Seed())
	}
	for _, n := range s.relayNodes {
		p.RelayNodes = append(p.RelayNodes, n)
	}
	for _, u := range s.users {
		p.Users = append(p.Users, u)
	}
	for _, d := range s.devices {
		p.Devices = append(p.Devices, d)
	}
	p.Releases = s.sortedReleasesLocked(false)
	return s.db.save(p)
}

// Close 关闭数据库。
func (s *Server) Close() error {
	s.stopOnce.Do(func() { close(s.stop) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// ---------- 客户端状态上报 ----------

type deviceReport struct {
	Endpoints    []netip.AddrPort
	NAT          string
	IPv6         bool
	PortMap      string
	Version      string
	Peers        []protocol.PeerStatus
	HomeRelay    int
	RelayLatency map[int]float64
	Time         time.Time
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	var req protocol.ReportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if len(req.Endpoints) > 24 {
		req.Endpoints = req.Endpoints[:24]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceByTokenLocked(r)
	if d == nil {
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	if s.reports == nil {
		s.reports = map[key.Public]*deviceReport{}
	}
	old := s.reports[d.NodeKey]
	s.reports[d.NodeKey] = &deviceReport{Endpoints: req.Endpoints, NAT: req.NAT, IPv6: req.IPv6, PortMap: req.PortMap, Version: req.Version, Peers: req.Peers,
		HomeRelay: req.HomeRelay, RelayLatency: req.RelayLatency, Time: time.Now()}
	if len(req.RelayLatency) > 32 {
		s.reports[d.NodeKey].RelayLatency = nil
	}
	d.LastSeen = time.Now()
	if v := req.Version; v != "" && len(v) <= 64 && v != d.Version {
		d.Version = v
		s.saveLocked()
	}
	s.setAdvertisedLocked(d, req.Routes)
	if req.OS != "" && req.OS != d.OS && protocol.ValidOS(req.OS) {
		// 系统标识变了（如飞牛 fnOS 应用开始报 "fnos"）：更新并通知其他设备，图标随之改变
		d.OS = req.OS
		s.saveLocked()
		s.bumpLocked(d.User)
	}
	// 候选地址变化才需要通知其他设备（连接方式变化只用于后台展示）
	if old == nil || !sameAddrs(old.Endpoints, req.Endpoints) || old.HomeRelay != req.HomeRelay {
		s.bumpLocked(d.User)
	}
	w.WriteHeader(http.StatusNoContent)
}

func sameAddrs(a, b []netip.AddrPort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// RelayStats 返回各设备经中继转发的字节数。
func (s *Server) RelayStats() map[key.Public]relay.Stat {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.relayStatsLocked()
}
