package control

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

// 用户面板：/user/ 提供网页，/user/api/ 提供接口。普通用户在这里注册、登录、管理自己的设备，
// 并批准新设备的登录请求（客户端不能注册账号，只能通过浏览器授权或已有账号密码登录）。
//
// 认证方式与管理后台相同：HttpOnly + SameSite=Strict 的会话 Cookie（Path=/user），
// 所有修改类请求必须带 X-MeshNet-User: 1 请求头。

const (
	userCookie     = "meshnet_user"
	userHeader     = "X-MeshNet-User"
	userSessionTTL = 7 * 24 * time.Hour
	userSessionMax = 30 * 24 * time.Hour // 无论是否活跃，登录满 30 天必须重新登录

	authCodeTTL      = 10 * time.Minute
	authPollInterval = 2 * time.Second
	maxPendingAuth   = 10000
	maxPendingPerIP  = 10 // 每个来源地址同时待批准的登录请求数

	signupPerHour = 5 // 每个来源地址每小时最多注册的账号数
)

type userState struct {
	sessions map[string]*adminSession // sha256(会话令牌) -> 会话
	pending  map[string]*pendingAuth  // 授权码 -> 待批准的设备登录
	signups  map[string][]time.Time   // 来源地址 -> 最近的注册时间
}

// pendingAuth 是一次浏览器授权登录：设备生成授权码，用户在网页上批准后设备即可取回令牌。
type pendingAuth struct {
	Code      string
	NodeKey   key.Public
	Hostname  string
	OS        string
	Created   time.Time
	Expires   time.Time
	Approved  string // 批准的账号
	Denied    bool
	IP        string // 发起请求的来源地址（限制每个来源的待批准数量）
	MachineID string
}

func (s *Server) registerUser() {
	s.mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/user/", http.StatusFound)
	})
	s.mux.Handle("GET /user/", webHandler("/user/", "user", "authorize"))

	s.mux.HandleFunc("GET /user/api/config", s.userConfig)
	s.mux.HandleFunc("POST /user/api/register", s.userRegister)
	s.mux.HandleFunc("POST /user/api/login", s.userLogin)
	s.mux.HandleFunc("POST /user/api/logout", s.userLogout)
	s.mux.HandleFunc("GET /user/api/me", s.requireUser(s.userMe))
	s.mux.HandleFunc("POST /user/api/me/password", s.requireUser(s.userChangePassword))
	s.mux.HandleFunc("GET /user/api/devices", s.requireUser(s.userListDevices))
	s.mux.HandleFunc("PATCH /user/api/devices/{id}", s.requireUser(s.userRenameDevice))
	s.mux.HandleFunc("DELETE /user/api/devices/{id}", s.requireUser(s.userDeleteDevice))
	s.mux.HandleFunc("PUT /user/api/devices/{id}/routes", s.requireUser(s.userSetRoutes))
	s.mux.HandleFunc("GET /user/api/authorize/{code}", s.requireUser(s.userGetAuthorize))
	s.mux.HandleFunc("POST /user/api/authorize/{code}", s.requireUser(s.userPostAuthorize))

	// 客户端使用的设备授权接口
	s.mux.HandleFunc("POST /api/auth/start", s.handleAuthStart)
	s.mux.HandleFunc("POST /api/auth/poll", s.handleAuthPoll)
}

// ---------- 会话 ----------

type userHandler func(w http.ResponseWriter, r *http.Request, user string)

func (s *Server) requireUser(h userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Header.Get(userHeader) != "1" {
			writeErr(w, http.StatusForbidden, "缺少请求头 "+userHeader)
			return
		}
		c, err := r.Cookie(userCookie)
		if err != nil || c.Value == "" {
			writeErr(w, http.StatusUnauthorized, "请先登录")
			return
		}
		s.mu.Lock()
		h0 := hashToken(c.Value)
		sess := s.user.sessions[h0]
		var name string
		if sess != nil && time.Now().Before(sess.expires) {
			if u := s.users[sess.user]; u != nil && !u.Disabled {
				name = u.Name
				sess.touch(time.Now(), userSessionTTL) // 活跃即续期
			}
		}
		if name == "" && sess != nil {
			delete(s.user.sessions, h0)
		}
		s.mu.Unlock()
		if name == "" {
			writeErr(w, http.StatusUnauthorized, "登录已过期，请重新登录")
			return
		}
		h(w, r, name)
	}
}

// startUserSessionLocked 创建会话并写入 Cookie。
func (s *Server) startUserSessionLocked(w http.ResponseWriter, r *http.Request, user string) {
	if s.user.sessions == nil {
		s.user.sessions = map[string]*adminSession{}
	}
	now := time.Now()
	for k, v := range s.user.sessions {
		if now.After(v.expires) {
			delete(s.user.sessions, k)
		}
	}
	tok := randHex(32)
	s.user.sessions[hashToken(tok)] = &adminSession{user: user, expires: now.Add(userSessionTTL), deadline: now.Add(userSessionMax)}
	http.SetCookie(w, &http.Cookie{
		Name:     userCookie,
		Value:    tok,
		Path:     "/user",
		HttpOnly: true,
		Secure:   s.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func decodeUser(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return false
	}
	return true
}

func (s *Server) userConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"allow_signup": s.allowSignup, "server": s.baseURL(r)})
}

func (s *Server) userRegister(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(userHeader) != "1" {
		writeErr(w, http.StatusForbidden, "缺少请求头 "+userHeader)
		return
	}
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !decodeUser(w, r, &req) {
		return
	}
	name := strings.ToLower(strings.TrimSpace(req.User))
	if !validUserName(name) {
		writeErr(w, http.StatusBadRequest, "用户名只能包含字母、数字和 - _ . @，最多 32 个字符")
		return
	}
	if len(req.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	s.mu.Lock()
	open := s.allowSignup
	s.mu.Unlock()
	if !open {
		writeErr(w, http.StatusForbidden, "本服务未开放注册，请联系管理员创建账号")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.allowSignup {
		writeErr(w, http.StatusForbidden, "本服务未开放注册，请联系管理员创建账号")
		return
	}
	if s.users[name] != nil {
		writeErr(w, http.StatusConflict, "用户名已被使用")
		return
	}
	ip := s.clientIP(r)
	if s.user.signups == nil {
		s.user.signups = map[string][]time.Time{}
	}
	now := time.Now()
	recent := s.user.signups[ip][:0]
	for _, t := range s.user.signups[ip] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if len(recent) >= signupPerHour {
		s.user.signups[ip] = recent
		writeErr(w, http.StatusTooManyRequests, "注册太频繁，请稍后再试")
		return
	}
	s.user.signups[ip] = append(recent, now)
	if len(s.user.signups) > 10000 { // 防止无限增长
		clear(s.user.signups)
	}

	u := &userRec{Name: name, PasswordHash: hash, Created: now, Admin: s.bootstrapAdminNameLocked(name)}
	s.users[name] = u
	if err := s.saveErrLocked(); err != nil {
		delete(s.users, name)
		s.logf("保存失败: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
		return
	}
	if u.Admin {
		s.eventLocked("user", name, "在网页上注册了账号 "+name+"（-admin 指定，成为管理员）")
	} else {
		s.eventLocked("user", name, "在网页上注册了账号 "+name)
	}
	s.startUserSessionLocked(w, r, name)
	writeJSON(w, http.StatusCreated, map[string]any{"user": name, "admin": u.Admin})
}

func (s *Server) userLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(userHeader) != "1" {
		writeErr(w, http.StatusForbidden, "缺少请求头 "+userHeader)
		return
	}
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !decodeUser(w, r, &req) {
		return
	}
	u, code, msg := s.verifyPassword(req.User, req.Password, s.clientIP(r))
	if u == nil {
		writeErr(w, code, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startUserSessionLocked(w, r, u.Name)
	writeJSON(w, http.StatusOK, map[string]any{"user": u.Name, "admin": u.Admin})
}

func (s *Server) userLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(userCookie); err == nil {
		s.mu.Lock()
		delete(s.user.sessions, hashToken(c.Value))
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: userCookie, Value: "", Path: "/user", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) userMe(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	writeJSON(w, http.StatusOK, map[string]any{"user": u.Name, "admin": u.Admin, "created": u.Created, "server": s.baseURL(r)})
}

func (s *Server) userChangePassword(w http.ResponseWriter, r *http.Request, user string) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if !decodeUser(w, r, &req) {
		return
	}
	if len(req.New) < 6 {
		writeErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	if u, _, _ := s.verifyPassword(user, req.Old, s.clientIP(r)); u == nil {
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
	u := s.users[user]
	if u == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	u.PasswordHash = hash
	// 其他浏览器上的登录全部失效，当前会话保留
	cur := ""
	if c, err := r.Cookie(userCookie); err == nil {
		cur = hashToken(c.Value)
	}
	s.endSessionsLocked(user, cur)
	s.eventLocked("user", user, "修改了密码")
	s.saveLocked()
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 设备 ----------

func (s *Server) userListDevices(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []adminDevice{}
	for _, d := range s.adminDevicesLocked() {
		if d.User == user {
			out = append(out, d)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ownDeviceLocked 返回属于该账号的设备；不属于时和不存在一样返回 nil，不泄露其他账号的设备。
func (s *Server) ownDeviceLocked(user, id string) *deviceRec {
	d := s.deviceByIDLocked(id)
	if d == nil || d.User != user {
		return nil
	}
	return d
}

func (s *Server) userRenameDevice(w http.ResponseWriter, r *http.Request, user string) {
	var req struct {
		Name string `json:"name"`
	}
	if !decodeUser(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "设备名不能为空")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.ownDeviceLocked(user, r.PathValue("id"))
	if d == nil {
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	old := d.Name
	d.Name = s.uniqueNameLocked(d.User, sanitizeName(req.Name), d)
	s.bumpLocked(d.User)
	s.eventLocked("device", d.User, fmt.Sprintf("设备 %s 重命名为 %s", old, d.Name))
	s.saveLocked()
	writeJSON(w, http.StatusOK, map[string]string{"name": d.Name})
}

func (s *Server) userDeleteDevice(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	d := s.ownDeviceLocked(user, r.PathValue("id"))
	if d == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	s.removeDeviceLocked(d)
	s.eventLocked("device", d.User, fmt.Sprintf("在用户面板移除了设备 %s", d.Name))
	s.saveLocked()
	s.mu.Unlock()
	s.kick(d.NodeKey, d.User)
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 设备浏览器授权 ----------

// 授权码字母表：去掉了容易混淆的 0 O 1 I L
const codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

func newAuthCode() string {
	b := make([]byte, 8)
	rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, codeAlphabet[int(c)%len(codeAlphabet)])
	}
	return string(out)
}

// normalizeCode 把用户输入的授权码规范成 XXXX-XXXX（忽略大小写、空格和横线）。
func normalizeCode(c string) string {
	c = strings.ToUpper(strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, c))
	if len(c) != 8 {
		return c
	}
	return c[:4] + "-" + c[4:]
}

func (s *Server) cleanPendingLocked(now time.Time) {
	for k, p := range s.user.pending {
		if now.After(p.Expires) {
			delete(s.user.pending, k)
		}
	}
}

func (s *Server) handleAuthStart(w http.ResponseWriter, r *http.Request) {
	var req protocol.AuthStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if req.NodeKey.IsZero() {
		writeErr(w, http.StatusBadRequest, "缺少设备公钥")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.user.pending == nil {
		s.user.pending = map[string]*pendingAuth{}
	}
	s.cleanPendingLocked(now)
	// 同一设备只保留最新的一次授权请求
	for k, p := range s.user.pending {
		if p.NodeKey == req.NodeKey {
			delete(s.user.pending, k)
		}
	}
	ip := s.clientIP(r)
	n := 0
	for _, p := range s.user.pending {
		if p.IP == ip {
			n++
		}
	}
	if n >= maxPendingPerIP {
		writeErr(w, http.StatusTooManyRequests, "这个网络发起的登录请求太多，请先完成或等待之前的请求过期（10 分钟）")
		return
	}
	if len(s.user.pending) >= maxPendingAuth {
		writeErr(w, http.StatusServiceUnavailable, "待授权的设备太多，请稍后再试")
		return
	}
	code := newAuthCode()
	for s.user.pending[code] != nil {
		code = newAuthCode()
	}
	s.user.pending[code] = &pendingAuth{
		Code: code, NodeKey: req.NodeKey,
		Hostname: sanitizeName(req.Hostname), OS: req.OS,
		Created: now, Expires: now.Add(authCodeTTL), IP: ip, MachineID: req.MachineID,
	}
	writeJSON(w, http.StatusOK, protocol.AuthStartResponse{
		Code:      code,
		URL:       s.baseURL(r) + "/user/authorize?code=" + code,
		ExpiresIn: int(authCodeTTL / time.Second),
		Interval:  int(authPollInterval / time.Second),
	})
}

func (s *Server) handleAuthPoll(w http.ResponseWriter, r *http.Request) {
	var req protocol.AuthPollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	code := normalizeCode(req.Code)
	p := s.user.pending[code]
	// 只有发起授权的设备（持有同一公钥）才能取回结果
	if p == nil || p.NodeKey != req.NodeKey || time.Now().After(p.Expires) {
		if p != nil && p.NodeKey == req.NodeKey {
			delete(s.user.pending, code)
		}
		writeErr(w, http.StatusGone, "授权码已过期，请重新登录")
		return
	}
	switch {
	case p.Denied:
		delete(s.user.pending, code)
		writeErr(w, http.StatusForbidden, "登录请求已被拒绝")
	case p.Approved == "":
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
	default:
		delete(s.user.pending, code)
		if s.userDisabledLocked(p.Approved) {
			writeErr(w, http.StatusForbidden, "账号已停用，请联系管理员")
			return
		}
		resp, status, msg := s.loginDeviceLocked(p.Approved, p.NodeKey, p.Hostname, p.OS, "浏览器授权", p.MachineID)
		if resp == nil {
			writeErr(w, status, msg)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

type authInfo struct {
	Code     string    `json:"code"`
	Hostname string    `json:"hostname"`
	OS       string    `json:"os"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires"`
	// Existing 表示该设备之前已登录过这个账号（重新登录会保留原虚拟 IP）
	Existing bool `json:"existing"`
}

func (s *Server) pendingForUserLocked(w http.ResponseWriter, r *http.Request, user string) *pendingAuth {
	code := normalizeCode(r.PathValue("code"))
	p := s.user.pending[code]
	if p == nil || time.Now().After(p.Expires) || p.Denied || p.Approved != "" {
		writeErr(w, http.StatusNotFound, "授权码无效或已过期，请在设备上重新发起登录")
		return nil
	}
	if d := s.devices[p.NodeKey]; d != nil && d.User != user {
		writeErr(w, http.StatusForbidden, "这台设备属于另一个账号。请用那个账号批准，或先在设备上退出登录")
		return nil
	}
	return p
}

func (s *Server) userGetAuthorize(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pendingForUserLocked(w, r, user)
	if p == nil {
		return
	}
	writeJSON(w, http.StatusOK, authInfo{
		Code: p.Code, Hostname: p.Hostname, OS: p.OS, Created: p.Created, Expires: p.Expires,
		Existing: s.devices[p.NodeKey] != nil,
	})
}

func (s *Server) userPostAuthorize(w http.ResponseWriter, r *http.Request, user string) {
	var req struct {
		Approve bool `json:"approve"`
	}
	if !decodeUser(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pendingForUserLocked(w, r, user)
	if p == nil {
		return
	}
	if req.Approve {
		p.Approved = user
		s.eventLocked("device", user, fmt.Sprintf("批准了设备 %s 的登录请求", p.Hostname))
	} else {
		p.Denied = true
		s.eventLocked("device", user, fmt.Sprintf("拒绝了设备 %s 的登录请求", p.Hostname))
	}
	w.WriteHeader(http.StatusNoContent)
}
