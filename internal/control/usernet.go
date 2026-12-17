package control

import (
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
)

// 用户面板中的“网络设置”：自定义虚拟网段、自建中继节点。

const (
	minUserPrefixBits = 16 // 自定义网段最大 /16
	maxUserPrefixBits = 24 // 最小 /24
	maxUserRelays     = 5  // 每个账号最多自建的中继节点数
)

func (s *Server) registerUserNetwork() {
	s.mux.HandleFunc("GET /user/api/network", s.requireUser(s.userGetNetwork))
	s.mux.HandleFunc("PUT /user/api/network", s.requireUser(s.userSetNetwork))
	s.mux.HandleFunc("GET /user/api/relays", s.requireUser(s.userListRelays))
	s.mux.HandleFunc("POST /user/api/relays", s.requireUser(s.userCreateRelay))
	s.mux.HandleFunc("PATCH /user/api/relays/{id}", s.requireUser(s.userUpdateRelay))
	s.mux.HandleFunc("DELETE /user/api/relays/{id}", s.requireUser(s.userDeleteRelay))
	s.mux.HandleFunc("POST /user/api/relays/{id}/join", s.requireUser(s.userRelayJoinToken))
}

// ---------- 虚拟网段 ----------

func (s *Server) networkInfoLocked(user string) map[string]any {
	u := s.users[user]
	n := s.deviceCountLocked(user)
	return map[string]any{
		"prefix":   s.prefixLocked(user).String(),
		"default":  s.opts.Prefix.String(),
		"custom":   u != nil && u.Prefix.IsValid(),
		"devices":  n,
		"min_bits": minUserPrefixBits,
		"max_bits": maxUserPrefixBits,
		"dns":      protocol.MagicDNSIP(s.prefixLocked(user)).String(),
	}
}

func (s *Server) userGetNetwork(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.networkInfoLocked(user))
}

// checkUserPrefix 检查账号自定义的网段，返回规范化后的网段或错误提示。
func checkUserPrefix(raw string) (netip.Prefix, string) {
	p, err := netip.ParsePrefix(strings.TrimSpace(raw))
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, "网段格式应为 IPv4 地址/掩码，如 10.66.0.0/16"
	}
	if p != p.Masked() {
		return netip.Prefix{}, fmt.Sprintf("%v 不是网段的起始地址，应为 %v", p, p.Masked())
	}
	if p.Bits() < minUserPrefixBits || p.Bits() > maxUserPrefixBits {
		return netip.Prefix{}, fmt.Sprintf("掩码应在 /%d 到 /%d 之间", minUserPrefixBits, maxUserPrefixBits)
	}
	if !protocol.IsPrivateRoute(p) {
		return netip.Prefix{}, "只能使用私网网段：10.0.0.0/8、172.16.0.0/12、192.168.0.0/16 或 100.64.0.0/10 内的地址"
	}
	return p, ""
}

// renumberLocked 把账号下的设备搬到新网段：尽量保留每台设备在网段里的序号（10.88.0.5 → 10.66.0.5），
// 放不下或冲突的再按顺序分配。返回 false 表示新网段装不下这么多设备。
func (s *Server) renumberLocked(user string, from, to netip.Prefix) bool {
	var devs []*deviceRec
	for _, d := range s.devices {
		if d.User == user {
			devs = append(devs, d)
		}
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].IP.Less(devs[j].IP) })
	base4 := func(p netip.Prefix) uint32 {
		b := p.Addr().As4()
		return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	}
	addr := func(v uint32) netip.Addr {
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	size := uint32(1) << (32 - to.Bits())
	dns := protocol.MagicDNSIP(to)
	usable := func(a netip.Addr) bool {
		v := base4(netip.PrefixFrom(a, 32)) - base4(to)
		return to.Contains(a) && v != 0 && v != size-1 && a != dns
	}
	used := map[netip.Addr]bool{}
	next := make(map[*deviceRec]netip.Addr, len(devs))
	var rest []*deviceRec
	for _, d := range devs {
		off := base4(netip.PrefixFrom(d.IP, 32)) - base4(from)
		if from.Contains(d.IP) && off < size {
			if a := addr(base4(to) + off); usable(a) && !used[a] {
				next[d], used[a] = a, true
				continue
			}
		}
		rest = append(rest, d)
	}
	cand := to.Addr()
	for _, d := range rest {
		for {
			cand = cand.Next()
			if !to.Contains(cand) {
				return false
			}
			if usable(cand) && !used[cand] {
				break
			}
		}
		next[d], used[cand] = cand, true
	}
	for d, a := range next {
		d.IP = a
	}
	return true
}

func (s *Server) userSetNetwork(w http.ResponseWriter, r *http.Request, user string) {
	var req struct {
		Prefix string `json:"prefix"` // 为空表示恢复默认网段
	}
	if !decodeUser(w, r, &req) {
		return
	}
	var p netip.Prefix
	if strings.TrimSpace(req.Prefix) != "" {
		var msg string
		if p, msg = checkUserPrefix(req.Prefix); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	if u == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	to := p
	if !to.IsValid() {
		to = s.opts.Prefix
	}
	from := s.prefixLocked(user)
	if to == from {
		u.Prefix = p
		s.saveLocked()
		writeJSON(w, http.StatusOK, s.networkInfoLocked(user))
		return
	}
	// 新网段不能和本账号设备转发的局域网重叠
	for _, d := range s.devices {
		if d.User != user {
			continue
		}
		for _, rt := range append(slices.Clone(d.Routes), d.ApprovedRoutes...) {
			if rt.Overlaps(to) {
				writeErr(w, http.StatusConflict, fmt.Sprintf("%v 与设备 %s 转发的局域网 %v 重叠，请换一个网段", to, d.Name, rt))
				return
			}
		}
	}
	old := map[*deviceRec]netip.Addr{}
	for _, d := range s.devices {
		if d.User == user {
			old[d] = d.IP
		}
	}
	if !s.renumberLocked(user, from, to) {
		for d, ip := range old {
			d.IP = ip
		}
		writeErr(w, http.StatusConflict, fmt.Sprintf("%v 放不下账号下的 %d 台设备，请选更大的网段", to, len(old)))
		return
	}
	oldPrefix := u.Prefix
	u.Prefix = p
	if err := s.saveErrLocked(); err != nil {
		for d, ip := range old {
			d.IP = ip
		}
		u.Prefix = oldPrefix
		s.logf("保存失败: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
		return
	}
	s.bumpLocked(user)
	s.eventLocked("user", user, fmt.Sprintf("虚拟网段从 %v 改为 %v，%d 台设备重新分配了地址", from, to, len(old)))
	writeJSON(w, http.StatusOK, s.networkInfoLocked(user))
}

// ---------- 自建中继节点 ----------

type userRelay struct {
	ID          int                      `json:"id"`
	Code        string                   `json:"code"`
	Name        string                   `json:"name"`
	URL         string                   `json:"url"`
	Port        int                      `json:"port,omitempty"`
	Enabled     bool                     `json:"enabled"`
	Joined      bool                     `json:"joined"`
	Online      bool                     `json:"online"`
	LastSeen    time.Time                `json:"last_seen,omitzero"`
	Version     string                   `json:"version,omitempty"`
	Addr        string                   `json:"addr,omitempty"`
	Hostname    string                   `json:"hostname,omitempty"`
	Clients     int                      `json:"clients"`
	JoinExpires time.Time                `json:"join_expires,omitzero"`
	STUNPort    int                      `json:"stun_port"`
	STUNOK      bool                     `json:"stun_ok"`
	STUNError   string                   `json:"stun_error,omitempty"`
	TLS         *protocol.RelayTLSStatus `json:"tls,omitempty"`
	InUse       int                      `json:"in_use"` // 以它为常驻中继的本账号在线设备数
}

func (s *Server) userRelaysLocked(user string) []userRelay {
	out := []userRelay{}
	for _, ar := range s.adminRelaysLocked() {
		if ar.Owner != user || ar.Builtin {
			continue
		}
		u := userRelay{ID: ar.ID, Code: ar.Code, Name: ar.Name, URL: ar.URL, Port: ar.Port, Enabled: ar.Enabled, Joined: ar.Joined, Online: ar.Online,
			LastSeen: ar.LastSeen, Version: ar.Version, Addr: ar.Addr, Hostname: ar.Hostname, Clients: ar.Clients,
			JoinExpires: ar.JoinExpires, STUNPort: ar.STUNPort, STUNOK: ar.STUNListening, STUNError: ar.STUNError, TLS: ar.TLS}
		for k, rep := range s.reports {
			if d := s.devices[k]; d != nil && d.User == user && s.online[k] && rep.HomeRelay == ar.ID {
				u.InUse++
			}
		}
		out = append(out, u)
	}
	return out
}

func (s *Server) userListRelays(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"relays": s.userRelaysLocked(user),
		"max":    maxUserRelays,
		"bin_ok": s.relayBinariesOK(),
		"server": s.baseURL(r),
	})
}

// ownRelayLocked 返回路径中指定的、属于该账号的节点。
func (s *Server) ownRelayLocked(w http.ResponseWriter, r *http.Request, user string) *relayNodeRec {
	id, _ := strconv.Atoi(r.PathValue("id"))
	n := s.relayNodes[id]
	if n == nil || n.Owner != user {
		writeErr(w, http.StatusNotFound, "中继节点不存在")
		return nil
	}
	return n
}

type userRelayJoin struct {
	Relay   userRelay `json:"relay"`
	Command string    `json:"command"`
	Expires time.Time `json:"expires"`
}

func (s *Server) userJoinInfoLocked(r *http.Request, user string, n *relayNodeRec, token string) userRelayJoin {
	info := userRelayJoin{Command: s.joinCommand(r, token), Expires: n.JoinExpires}
	for _, x := range s.userRelaysLocked(user) {
		if x.ID == n.ID {
			info.Relay = x
		}
	}
	return info
}

func (s *Server) userCreateRelay(w http.ResponseWriter, r *http.Request, user string) {
	var in relayInput
	if !decodeUser(w, r, &in) {
		return
	}
	if in.Name == nil || in.URL == nil {
		writeErr(w, http.StatusBadRequest, "请填写名称和地址")
		return
	}
	in.Code = nil // 代号由服务器分配，避免和公共节点冲突
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.relayNodes {
		if x.Owner == user {
			n++
		}
	}
	if n >= maxUserRelays {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("每个账号最多添加 %d 个中继节点", maxUserRelays))
		return
	}
	if msg := s.relayConflictLocked(0, nil, in.URL); msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	id := s.nextRelayIDLocked()
	code := fmt.Sprintf("u%d", id)
	for s.relayConflictLocked(0, &code, nil) != "" {
		code += "x"
	}
	rn := &relayNodeRec{ID: id, Code: code, Name: *in.Name, URL: *in.URL, Enabled: true, Created: time.Now(), STUNPort: DefaultRelaySTUNPort, Owner: user}
	if in.STUNPort != nil {
		rn.STUNPort = *in.STUNPort
	}
	token := s.newJoinTokenLocked(rn)
	s.relayNodes[id] = rn
	if err := s.saveErrLocked(); err != nil {
		delete(s.relayNodes, id)
		s.logf("保存失败: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
		return
	}
	s.eventLocked("relay", user, fmt.Sprintf("用户 %s 添加了自建中继节点 %s（%s）", user, rn.Name, rn.URL))
	writeJSON(w, http.StatusOK, s.userJoinInfoLocked(r, user, rn, token))
}

func (s *Server) userUpdateRelay(w http.ResponseWriter, r *http.Request, user string) {
	var in relayInput
	if !decodeUser(w, r, &in) {
		return
	}
	in.Code = nil
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.ownRelayLocked(w, r, user)
	if n == nil {
		return
	}
	if msg := s.relayConflictLocked(n.ID, nil, in.URL); msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	changed := false
	if in.Name != nil && *in.Name != n.Name {
		n.Name, changed = *in.Name, true
	}
	if in.URL != nil && *in.URL != n.URL {
		n.URL, changed = *in.URL, true
	}
	if in.STUNPort != nil && *in.STUNPort != n.STUNPort {
		n.STUNPort, changed = *in.STUNPort, true
	}
	if in.Enabled != nil && *in.Enabled != n.Enabled {
		n.Enabled, changed = *in.Enabled, true
	}
	if changed {
		s.saveLocked()
		s.checkRelaysLocked()
		s.eventLocked("relay", user, fmt.Sprintf("用户 %s 修改了自建中继节点 %s", user, n.Name))
	}
	for _, x := range s.userRelaysLocked(user) {
		if x.ID == n.ID {
			writeJSON(w, http.StatusOK, x)
		}
	}
}

func (s *Server) userDeleteRelay(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.ownRelayLocked(w, r, user)
	if n == nil {
		return
	}
	delete(s.relayNodes, n.ID)
	delete(s.relayState, n.ID)
	s.saveLocked()
	s.checkRelaysLocked()
	s.eventLocked("relay", user, fmt.Sprintf("用户 %s 删除了自建中继节点 %s", user, n.Name))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) userRelayJoinToken(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.ownRelayLocked(w, r, user)
	if n == nil {
		return
	}
	token := s.newJoinTokenLocked(n)
	s.saveLocked()
	writeJSON(w, http.StatusOK, s.userJoinInfoLocked(r, user, n, token))
}
