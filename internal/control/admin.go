package control

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/ui"
)

// 管理后台：/admin/ 提供网页，/admin/api/ 提供接口。
//
// 认证：管理员用自己的账号密码登录，获得 HttpOnly + SameSite=Strict 的会话 Cookie。
// 防跨站请求：所有修改类请求必须带 X-MeshNet-Admin: 1 请求头（跨站表单无法设置自定义请求头）。

//go:embed web
var webFS embed.FS

const (
	adminCookie     = "meshnet_admin"
	adminHeader     = "X-MeshNet-Admin"
	adminSessionTTL = 12 * time.Hour
	adminSessionMax = 7 * 24 * time.Hour // 无论是否活跃，登录满 7 天必须重新登录
	maxLoginFails   = 5
	loginLockTime   = 5 * time.Minute
)

type adminState struct {
	sessions map[string]*adminSession // sha256(会话令牌) -> 会话
	fails    map[string]*loginFail    // 用户名 + 来源地址 -> 连续失败记录
	pwLimit  rateLimiter              // 每个来源地址校验密码的频率
}

type adminSession struct {
	user     string
	expires  time.Time // 空闲过期时间，活跃即续期
	deadline time.Time // 绝对过期时间，不续期
}

// touch 续期会话：空闲过期时间往后推 ttl，但不超过绝对过期时间。
func (a *adminSession) touch(now time.Time, ttl time.Duration) {
	a.expires = now.Add(ttl)
	if !a.deadline.IsZero() && a.expires.After(a.deadline) {
		a.expires = a.deadline
	}
}

type loginFail struct {
	count int
	last  time.Time // 最近一次失败
	until time.Time // 锁定截止时间
}

func (s *Server) endAdminSessionsLocked(user string) {
	for k, v := range s.admin.sessions {
		if v.user == user {
			delete(s.admin.sessions, k)
		}
	}
}

// endSessionsLocked 让某个账号在用户面板和管理后台的所有网页会话失效
// （改密码、重置密码、停用、删除账号时）。keep 中的会话（sha256 后的令牌）保留。
func (s *Server) endSessionsLocked(user string, keep ...string) {
	for _, m := range []map[string]*adminSession{s.admin.sessions, s.user.sessions} {
		for k, v := range m {
			if v.user == user && !slices.Contains(keep, k) {
				delete(m, k)
			}
		}
	}
}

// dummyHash 用于用户不存在时也执行一次 bcrypt 比较，避免通过响应时间判断用户是否存在。
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("meshnet-dummy-password"), bcrypt.DefaultCost)

// webHandler 提供 web/<section>/ 下的页面，找不到的文件再到 web/shared/ 中找（公共样式与脚本）。
// spa 中列出的路径（不含前缀）都返回 index.html，由前端按地址显示对应页面。
func webHandler(prefix, section string, spa ...string) http.Handler {
	own, _ := fs.Sub(webFS, "web/"+section)
	shared, _ := fs.Sub(webFS, "web/shared")
	ownSrv, sharedSrv := http.FileServer(http.FS(own)), http.FileServer(http.FS(shared))
	art := http.FileServerFS(ui.Assets)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		name := strings.TrimPrefix(r.URL.Path, prefix)
		if slices.Contains(spa, name) {
			name = ""
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + name
		if section == "home" && strings.HasSuffix(name, ".svg") {
			art.ServeHTTP(w, r2)
			return
		}
		if name != "" {
			if _, err := fs.Stat(own, name); err != nil {
				sharedSrv.ServeHTTP(w, r2)
				return
			}
		}
		ownSrv.ServeHTTP(w, r2)
	})
}

func (s *Server) registerAdmin() {
	s.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	s.mux.Handle("GET /admin/", webHandler("/admin/", "admin"))

	s.mux.HandleFunc("POST /admin/api/login", s.adminLogin)
	s.mux.HandleFunc("POST /admin/api/logout", s.adminLogout)
	s.mux.HandleFunc("GET /admin/api/me", s.requireAdmin(s.adminMe))
	s.mux.HandleFunc("POST /admin/api/me/password", s.requireAdmin(s.adminChangeOwnPassword))
	s.mux.HandleFunc("GET /admin/api/overview", s.requireAdmin(s.adminOverview))
	s.mux.HandleFunc("GET /admin/api/devices", s.requireAdmin(s.adminListDevices))
	s.mux.HandleFunc("PATCH /admin/api/devices/{id}", s.requireAdmin(s.adminRenameDevice))
	s.mux.HandleFunc("DELETE /admin/api/devices/{id}", s.requireAdmin(s.adminDeleteDevice))
	s.mux.HandleFunc("PUT /admin/api/devices/{id}/routes", s.requireAdmin(s.adminSetRoutes))
	s.mux.HandleFunc("GET /admin/api/users", s.requireAdmin(s.adminListUsers))
	s.mux.HandleFunc("POST /admin/api/users", s.requireAdmin(s.adminCreateUser))
	s.mux.HandleFunc("PATCH /admin/api/users/{name}", s.requireAdmin(s.adminUpdateUser))
	s.mux.HandleFunc("DELETE /admin/api/users/{name}", s.requireAdmin(s.adminDeleteUser))
	s.mux.HandleFunc("GET /admin/api/settings", s.requireAdmin(s.adminGetSettings))
	s.mux.HandleFunc("PUT /admin/api/settings", s.requireAdmin(s.adminPutSettings))
}

// ---------- 会话 ----------

type adminHandler func(w http.ResponseWriter, r *http.Request, admin string)

func (s *Server) requireAdmin(h adminHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Header.Get(adminHeader) != "1" {
			writeErr(w, http.StatusForbidden, "缺少请求头 "+adminHeader)
			return
		}
		c, err := r.Cookie(adminCookie)
		if err != nil || c.Value == "" {
			writeErr(w, http.StatusUnauthorized, "请先登录")
			return
		}
		s.mu.Lock()
		h0 := hashToken(c.Value)
		sess := s.admin.sessions[h0]
		var name string
		if sess != nil && time.Now().Before(sess.expires) {
			if u := s.users[sess.user]; u != nil && u.Admin && !u.Disabled {
				name = u.Name
				sess.touch(time.Now(), adminSessionTTL) // 活跃即续期
			}
		}
		if name == "" && sess != nil {
			delete(s.admin.sessions, h0)
		}
		s.mu.Unlock()
		if name == "" {
			writeErr(w, http.StatusUnauthorized, "登录已过期，请重新登录")
			return
		}
		h(w, r, name)
	}
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(adminHeader) != "1" {
		writeErr(w, http.StatusForbidden, "缺少请求头 "+adminHeader)
		return
	}
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	u, code, msg := s.verifyPassword(req.User, req.Password, s.clientIP(r))
	if u == nil {
		writeErr(w, code, msg)
		return
	}
	if !u.Admin {
		writeErr(w, http.StatusForbidden, "该账号不是管理员")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tok := randHex(32)
	if s.admin.sessions == nil {
		s.admin.sessions = map[string]*adminSession{}
	}
	// 顺便清理过期会话
	for k, v := range s.admin.sessions {
		if time.Now().After(v.expires) {
			delete(s.admin.sessions, k)
		}
	}
	now := time.Now()
	s.admin.sessions[hashToken(tok)] = &adminSession{user: u.Name, expires: now.Add(adminSessionTTL), deadline: now.Add(adminSessionMax)}
	s.eventLocked("admin", u.Name, "登录了管理后台")
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    tok,
		Path:     "/admin",
		HttpOnly: true,
		Secure:   s.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"user": u.Name})
}

func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(adminCookie); err == nil {
		s.mu.Lock()
		delete(s.admin.sessions, hashToken(c.Value))
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: "", Path: "/admin", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) adminMe(w http.ResponseWriter, r *http.Request, admin string) {
	writeJSON(w, http.StatusOK, map[string]string{"user": admin})
}

func (s *Server) adminChangeOwnPassword(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	if len(req.New) < 6 {
		writeErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	if u, _, _ := s.verifyPassword(admin, req.Old, s.clientIP(r)); u == nil {
		writeErr(w, http.StatusBadRequest, "当前密码不正确")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.New), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[admin]
	if u == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	old := u.PasswordHash
	u.PasswordHash = hash
	if err := s.saveErrLocked(); err != nil {
		u.PasswordHash = old
		s.logf("保存失败: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，密码没有修改，请稍后重试")
		return
	}
	// 其他地方登录的管理后台和用户面板会话全部失效，只保留当前这个
	cur := ""
	if c, err := r.Cookie(adminCookie); err == nil {
		cur = hashToken(c.Value)
	}
	s.endSessionsLocked(admin, cur)
	s.eventLocked("admin", admin, "修改了自己的密码，其他登录已全部退出")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 概览与设备 ----------

type adminPeer struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Direct    bool    `json:"direct"`
	Addr      string  `json:"addr,omitempty"`
	LatencyMs float64 `json:"latency_ms,omitempty"`
	LossPct   float64 `json:"loss_pct,omitempty"`
	Copies    int     `json:"copies,omitempty"`
	LAN       bool    `json:"lan,omitempty"`
	Idle      bool    `json:"idle,omitempty"`
}

type adminDevice struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	User      string     `json:"user"`
	OS        string     `json:"os"`
	IP        netip.Addr `json:"ip"`
	Online    bool       `json:"online"`
	LastSeen  time.Time  `json:"last_seen"`
	Created   time.Time  `json:"created"`
	Endpoints []string   `json:"endpoints"`
	NAT       string     `json:"nat,omitempty"`
	IPv6      bool       `json:"ipv6,omitempty"`
	// Routes 是设备申请转发的网段，ApprovedRoutes 是其中已批准（正在生效）的
	Routes         []netip.Prefix `json:"routes"`
	ApprovedRoutes []netip.Prefix `json:"approved_routes"`
	PortMap        string         `json:"portmap,omitempty"`
	Version        string         `json:"version,omitempty"`
	DNSName        string         `json:"dns_name,omitempty"`
	RelaySent      uint64         `json:"relay_sent"`
	RelayReceived  uint64         `json:"relay_received"`
	HomeRelay      string         `json:"home_relay,omitempty"` // 常驻中继（有多个中继节点时）
	Peers          []adminPeer    `json:"peers"`
}

func (s *Server) adminDevicesLocked() []adminDevice {
	stats := s.relayStatsLocked()
	byKey := map[key.Public]*deviceRec{}
	for _, d := range s.devices {
		byKey[d.NodeKey] = d
	}
	out := make([]adminDevice, 0, len(s.devices))
	for _, d := range s.devices {
		ad := adminDevice{
			ID: d.ID, Name: d.Name, DNSName: protocol.FQDN(d.Name), User: d.User, OS: d.OS, IP: d.IP,
			Online: s.online[d.NodeKey], LastSeen: d.LastSeen, Created: d.Created, Version: d.Version,
			Endpoints: []string{}, Peers: []adminPeer{},
			Routes: append([]netip.Prefix{}, d.Routes...), ApprovedRoutes: append([]netip.Prefix{}, effectiveRoutes(d)...),
		}
		st := stats[d.NodeKey]
		ad.RelaySent, ad.RelayReceived = st.BytesSent, st.BytesReceived
		if rep := s.reports[d.NodeKey]; rep != nil && ad.Online {
			for _, ep := range rep.Endpoints {
				ad.Endpoints = append(ad.Endpoints, ep.String())
			}
			ad.NAT, ad.IPv6, ad.PortMap = rep.NAT, rep.IPv6, rep.PortMap
			if rep.Version != "" {
				ad.Version = rep.Version
			}
			if len(s.relayNodes) > 0 {
				ad.HomeRelay = s.relayNameLocked(rep.HomeRelay)
			}
			for _, ps := range rep.Peers {
				pd := byKey[ps.NodeKey]
				if pd == nil {
					continue
				}
				ap := adminPeer{ID: pd.ID, Name: pd.Name, Direct: ps.Direct, LatencyMs: ps.LatencyMs, LossPct: ps.LossPct, Copies: ps.Copies, LAN: ps.LAN, Idle: ps.Idle}
				if ps.Addr.IsValid() {
					ap.Addr = ps.Addr.String()
				}
				ad.Peers = append(ad.Peers, ap)
			}
		}
		out = append(out, ad)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].User != out[j].User {
			return out[i].User < out[j].User
		}
		return out[i].IP.Less(out[j].IP)
	})
	return out
}

func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	devs := s.adminDevicesLocked()
	online, direct, relayed := 0, 0, 0
	var relayBytes uint64
	isOnline := map[string]bool{}
	for _, d := range devs {
		if d.Online {
			online++
			isOnline[d.ID] = true
		}
		relayBytes += d.RelaySent
	}
	// 设备对：两端都在线才算；双方任一方报告直连即算直连（与网页上的拓扑图一致）
	pairDirect := map[[2]string]bool{}
	for _, d := range devs {
		for _, p := range d.Peers {
			if !isOnline[d.ID] || !isOnline[p.ID] {
				continue
			}
			pair := [2]string{d.ID, p.ID}
			if pair[0] > pair[1] {
				pair[0], pair[1] = pair[1], pair[0]
			}
			pairDirect[pair] = pairDirect[pair] || p.Direct
		}
	}
	for _, d := range pairDirect {
		if d {
			direct++
		} else {
			relayed++
		}
	}
	admins := 0
	for _, u := range s.users {
		if u.Admin {
			admins++
		}
	}
	events := make([]Event, 0, 50)
	for i := len(s.events) - 1; i >= 0 && len(events) < 50; i-- {
		events = append(events, s.events[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users":        len(s.users),
		"admins":       admins,
		"devices":      len(devs),
		"machines":     s.machinesLocked(),
		"online":       online,
		"direct_links": direct,
		"relay_links":  relayed,
		"relay_bytes":  relayBytes,
		"allow_signup": s.allowSignup,
		"events":       events,
		"topology":     devs,
	})
}

func (s *Server) adminListDevices(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.adminDevicesLocked())
}

func (s *Server) deviceByIDLocked(id string) *deviceRec {
	for _, d := range s.devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (s *Server) adminRenameDevice(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Name string `json:"name"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "设备名不能为空")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceByIDLocked(r.PathValue("id"))
	if d == nil {
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	old := d.Name
	d.Name = s.uniqueNameLocked(d.User, sanitizeName(req.Name), d)
	s.bumpLocked(d.User)
	s.eventLocked("admin", d.User, fmt.Sprintf("管理员 %s 将设备 %s 重命名为 %s", admin, old, d.Name))
	s.saveLocked()
	writeJSON(w, http.StatusOK, map[string]string{"name": d.Name})
}

func (s *Server) adminDeleteDevice(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	d := s.deviceByIDLocked(r.PathValue("id"))
	if d == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	s.removeDeviceLocked(d)
	s.eventLocked("admin", d.User, fmt.Sprintf("管理员 %s 移除了设备 %s", admin, d.Name))
	s.saveLocked()
	s.mu.Unlock()
	s.kick(d.NodeKey, d.User)
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 账号 ----------

type adminUser struct {
	Name          string    `json:"name"`
	Admin         bool      `json:"admin"`
	Disabled      bool      `json:"disabled"`
	Created       time.Time `json:"created"`
	Devices       int       `json:"devices"`
	OnlineDevices int       `json:"online_devices"`
}

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]adminUser, 0, len(s.users))
	for _, u := range s.users {
		au := adminUser{Name: u.Name, Admin: u.Admin, Disabled: u.Disabled, Created: u.Created}
		for _, d := range s.devices {
			if d.User == u.Name {
				au.Devices++
				if s.online[d.NodeKey] {
					au.OnlineDevices++
				}
			}
		}
		out = append(out, au)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, out)
}

func validUserName(n string) bool {
	if n == "" || len([]rune(n)) > 32 {
		return false
	}
	for _, r := range n {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' || r == '@') {
			return false
		}
	}
	return true
}

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Admin    bool   `json:"admin"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	name := strings.ToLower(strings.TrimSpace(req.Name))
	if !validUserName(name) {
		writeErr(w, http.StatusBadRequest, "用户名只能包含字母、数字和 - _ . @，最多 32 个字符")
		return
	}
	if len(req.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[name] != nil {
		writeErr(w, http.StatusConflict, "用户名已存在")
		return
	}
	s.users[name] = &userRec{Name: name, PasswordHash: hash, Admin: req.Admin, Created: time.Now()}
	role := "账号"
	if req.Admin {
		role = "管理员账号"
	}
	s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 创建了%s %s", admin, role, name))
	s.saveLocked()
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) adminUpdateUser(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Admin    *bool   `json:"admin"`
		Disabled *bool   `json:"disabled"`
		Password *string `json:"password"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	if name == admin && ((req.Admin != nil && !*req.Admin) || (req.Disabled != nil && *req.Disabled)) {
		writeErr(w, http.StatusBadRequest, "不能取消自己的管理员身份或停用自己")
		return
	}
	var hash []byte
	if req.Password != nil {
		if len(*req.Password) < 6 {
			writeErr(w, http.StatusBadRequest, "密码至少 6 位")
			return
		}
		var err error
		if hash, err = bcrypt.GenerateFromPassword([]byte(*req.Password), bcrypt.DefaultCost); err != nil {
			writeErr(w, http.StatusInternalServerError, "内部错误")
			return
		}
	}

	s.mu.Lock()
	u := s.users[name]
	if u == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	var kick []key.Public
	if req.Admin != nil && *req.Admin != u.Admin {
		u.Admin = *req.Admin
		if u.Admin {
			s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 将 %s 设为管理员", admin, name))
		} else {
			s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 取消了 %s 的管理员身份", admin, name))
		}
	}
	if req.Disabled != nil && *req.Disabled != u.Disabled {
		u.Disabled = *req.Disabled
		if u.Disabled {
			// 停用后断开该账号所有设备（设备再次连接时会被拒绝）
			for _, d := range s.devices {
				if d.User == name {
					kick = append(kick, d.NodeKey)
				}
			}
			s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 停用了账号 %s", admin, name))
		} else {
			s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 启用了账号 %s", admin, name))
		}
		s.bumpLocked(name)
	}
	if hash != nil {
		u.PasswordHash = hash
		s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 重置了 %s 的密码", admin, name))
	}
	if hash != nil || u.Disabled || !u.Admin {
		// 重置密码、停用后，原来登录的网页全部退出；取消管理员后，管理后台的会话也一并失效
		if hash != nil || u.Disabled {
			s.endSessionsLocked(name)
		} else {
			s.endAdminSessionsLocked(name)
		}
	}
	s.saveLocked()
	s.mu.Unlock()
	for _, k := range kick {
		s.kick(k, name)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminDeleteUser(w http.ResponseWriter, r *http.Request, admin string) {
	name := r.PathValue("name")
	if name == admin {
		writeErr(w, http.StatusBadRequest, "不能删除自己")
		return
	}
	s.mu.Lock()
	if s.users[name] == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	var kick []key.Public
	for _, d := range s.devices {
		if d.User == name {
			kick = append(kick, d.NodeKey)
			s.removeDeviceLocked(d)
		}
	}
	delete(s.users, name)
	delete(s.versions, name)
	for id, n := range s.relayNodes {
		if n.Owner == name { // 账号自建的中继节点一并删除（节点下次心跳时被拒绝）
			delete(s.relayNodes, id)
			delete(s.relayState, id)
		}
	}
	s.checkRelaysLocked()
	s.endSessionsLocked(name) // 同名账号以后重新注册，旧 Cookie 也不能登录
	s.eventLocked("admin", name, fmt.Sprintf("管理员 %s 删除了账号 %s 及其 %d 台设备", admin, name, len(kick)))
	s.saveLocked()
	s.mu.Unlock()
	for _, k := range kick {
		s.kick(k, name)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 设置 ----------

func (s *Server) adminGetSettings(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"allow_signup": s.allowSignup})
}

func (s *Server) adminPutSettings(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		AllowSignup *bool `json:"allow_signup"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.AllowSignup != nil && *req.AllowSignup != s.allowSignup {
		s.allowSignup = *req.AllowSignup
		state := "关闭"
		if s.allowSignup {
			state = "开启"
		}
		s.eventLocked("admin", "", fmt.Sprintf("管理员 %s %s了开放注册", admin, state))
		s.saveLocked()
	}
	writeJSON(w, http.StatusOK, map[string]any{"allow_signup": s.allowSignup})
}

func decodeAdmin(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return false
	}
	return true
}
