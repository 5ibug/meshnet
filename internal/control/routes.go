package control

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/protocol"
)

// 子网路由：设备在上报中申请转发局域网网段（deviceRec.Routes），账号主人在用户面板（或管理员在后台）
// 批准（deviceRec.ApprovedRoutes）。两者的交集下发给同账号的其他设备（protocol.Node.Routes）。

// effectiveRoutes 返回设备申请且已批准的网段。
func effectiveRoutes(d *deviceRec) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range d.Routes {
		if slices.Contains(d.ApprovedRoutes, p) {
			out = append(out, p)
		}
	}
	return out
}

// setAdvertisedLocked 更新设备申请转发的网段（来自客户端上报），返回是否有变化。
func (s *Server) setAdvertisedLocked(d *deviceRec, routes []netip.Prefix) bool {
	// 无效的网段直接忽略（客户端已经检查过，这里防御旧客户端或伪造请求）
	var valid, public []netip.Prefix
	for _, p := range routes {
		if protocol.CheckRoute(p, s.prefixLocked(d.User)) != nil || slices.Contains(valid, p) || len(valid) >= protocol.MaxRoutes {
			continue
		}
		if !s.routeAllowed(p) {
			public = append(public, p)
			continue
		}
		valid = append(valid, p)
	}
	if len(public) > 0 && !slices.Equal(public, s.rejectedRoutes[d.NodeKey]) {
		if s.rejectedRoutes == nil {
			s.rejectedRoutes = map[key.Public][]netip.Prefix{}
		}
		s.rejectedRoutes[d.NodeKey] = public
		s.eventLocked("device", d.User, fmt.Sprintf("设备 %s 申请转发的 %s 是公网网段，本服务只允许转发局域网（私网）网段，已忽略", d.Name, protocol.FormatRoutes(public)))
	}
	protocol.SortPrefixes(valid)
	if slices.Equal(valid, d.Routes) {
		return false
	}
	before := effectiveRoutes(d)
	var added []netip.Prefix
	for _, p := range valid {
		if !slices.Contains(d.Routes, p) && !slices.Contains(d.ApprovedRoutes, p) {
			added = append(added, p)
		}
	}
	d.Routes = valid
	if len(added) > 0 {
		s.eventLocked("device", d.User, fmt.Sprintf("设备 %s 申请转发 %s，需要在用户面板批准", d.Name, protocol.FormatRoutes(added)))
	}
	if !slices.Equal(before, effectiveRoutes(d)) {
		s.bumpLocked(d.User)
	}
	s.saveLocked()
	return true
}

// routeAllowed 判断本服务是否允许转发该网段（默认只允许私网网段，见 Options.AllowPublicRoutes）。
func (s *Server) routeAllowed(p netip.Prefix) bool {
	return s.opts.AllowPublicRoutes || protocol.IsPrivateRoute(p)
}

// dropDisallowedRoutesLocked 在启动时移除不再允许的网段（例如旧版本批准过的公网网段）。
func (s *Server) dropDisallowedRoutesLocked() {
	changed := false
	for _, d := range s.devices {
		keep := func(ps []netip.Prefix) []netip.Prefix {
			out := ps[:0:0]
			for _, p := range ps {
				if s.routeAllowed(p) {
					out = append(out, p)
				} else {
					changed = true
					s.logf("设备 %s（账号 %s）的公网网段 %v 不再允许转发，已移除", d.Name, d.User, p)
				}
			}
			return out
		}
		d.Routes, d.ApprovedRoutes = keep(d.Routes), keep(d.ApprovedRoutes)
	}
	if changed {
		s.saveLocked()
	}
}

// setApprovedLocked 设置设备已批准的网段（只能批准设备申请过的网段）。
func (s *Server) setApprovedLocked(d *deviceRec, approved []netip.Prefix, by string) (int, string) {
	var out []netip.Prefix
	for _, p := range approved {
		if !slices.Contains(d.Routes, p) {
			return http.StatusBadRequest, fmt.Sprintf("设备没有申请转发 %v", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	protocol.SortPrefixes(out)
	if slices.Equal(out, effectiveRoutes(d)) {
		return 0, ""
	}
	// 只保留仍在申请中的批准记录；设备撤回申请后再次申请需要重新批准
	d.ApprovedRoutes = out
	s.bumpLocked(d.User)
	if len(out) == 0 {
		s.eventLocked("device", d.User, fmt.Sprintf("%s 停用了设备 %s 的子网路由", by, d.Name))
	} else {
		s.eventLocked("device", d.User, fmt.Sprintf("%s 批准设备 %s 转发 %s", by, d.Name, protocol.FormatRoutes(out)))
	}
	s.saveLocked()
	return 0, ""
}

type routesRequest struct {
	Approved []netip.Prefix `json:"approved"`
}

func (s *Server) userSetRoutes(w http.ResponseWriter, r *http.Request, user string) {
	var req routesRequest
	if !decodeUser(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.ownDeviceLocked(user, r.PathValue("id"))
	if d == nil {
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	if code, msg := s.setApprovedLocked(d, req.Approved, "账号主人"); code != 0 {
		writeErr(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approved_routes": effectiveRoutes(d)})
}

func (s *Server) adminSetRoutes(w http.ResponseWriter, r *http.Request, admin string) {
	var req routesRequest
	if !decodeAdmin(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceByIDLocked(r.PathValue("id"))
	if d == nil {
		writeErr(w, http.StatusNotFound, "设备不存在")
		return
	}
	if code, msg := s.setApprovedLocked(d, req.Approved, "管理员 "+admin); code != 0 {
		writeErr(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approved_routes": effectiveRoutes(d)})
}

// SetApprovedRoutes 批准某账号下某台设备转发的网段（供命令行工具和测试使用）。
func (s *Server) SetApprovedRoutes(user, deviceName string, approved []netip.Prefix) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if d.User == user && d.Name == deviceName {
			if _, msg := s.setApprovedLocked(d, approved, "命令行"); msg != "" {
				return errors.New(msg)
			}
			return nil
		}
	}
	return fmt.Errorf("账号 %s 下没有设备 %s", user, deviceName)
}
