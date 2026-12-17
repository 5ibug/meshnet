package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
)

// 公告（消息中心）：管理员在后台发布，所有账号的设备都能收到。
// 强制公告在客户端第一次拿到（未读）时弹窗；普通消息只在消息中心列表里显示。
// 已读状态按机器记录（deviceRec.MachineID），同一台电脑重装客户端或重新登录不会再弹一次。

const (
	maxMessageTitle = 100
	maxMessageBody  = 5000
)

type messageRec struct {
	ID      int64
	Kind    string
	Title   string
	Body    string
	Author  string
	Created time.Time
	reads   map[string]readRec // 读者（机器标识或 dev:设备 ID）-> 已读记录
}

type readRec struct {
	User   string
	Device string // 标记已读时的设备名
	Time   time.Time
}

var machineIDRe = regexp.MustCompile(`^[0-9a-f]{32,64}$`)

// validMachineID 检查客户端上报的机器标识（系统机器 ID 的 SHA-256 十六进制）。
func validMachineID(id string) bool { return machineIDRe.MatchString(id) }

// readerLocked 返回设备的已读记录键：有机器标识时按机器，否则按设备。
func readerOf(d *deviceRec) string {
	if d.MachineID != "" {
		return d.MachineID
	}
	return "dev:" + d.ID
}

func (s *Server) registerMessages() {
	s.mux.HandleFunc("GET /api/messages", s.handleMessages)
	s.mux.HandleFunc("POST /api/messages/read", s.handleMessagesRead)
	s.mux.HandleFunc("GET /api/links", s.handleLinks)

	s.mux.HandleFunc("GET /admin/api/messages", s.requireAdmin(s.adminListMessages))
	s.mux.HandleFunc("POST /admin/api/messages", s.requireAdmin(s.adminCreateMessage))
	s.mux.HandleFunc("PATCH /admin/api/messages/{id}", s.requireAdmin(s.adminUpdateMessage))
	s.mux.HandleFunc("DELETE /admin/api/messages/{id}", s.requireAdmin(s.adminDeleteMessage))
}

func (s *Server) loadMessages() error {
	if s.db == nil {
		return nil
	}
	ms, err := s.db.loadMessages()
	if err != nil {
		return fmt.Errorf("读取公告: %w", err)
	}
	s.messages = ms
	return nil
}

// ---------- 客户端 ----------

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceByTokenLocked(r)
	if d == nil {
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	reader := readerOf(d)
	resp := protocol.MessagesResponse{Messages: []protocol.Message{}}
	for i := len(s.messages) - 1; i >= 0; i-- {
		m := s.messages[i]
		_, read := m.reads[reader]
		resp.Messages = append(resp.Messages, protocol.Message{ID: m.ID, Kind: m.Kind, Title: m.Title, Body: m.Body, Time: m.Created, Read: read})
		if !read {
			resp.Unread++
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMessagesRead(w http.ResponseWriter, r *http.Request) {
	var req protocol.MessagesReadRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceByTokenLocked(r)
	if d == nil {
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	reader := readerOf(d)
	rec := readRec{User: d.User, Device: d.Name, Time: time.Now()}
	want := map[int64]bool{}
	for _, id := range req.IDs {
		want[id] = true
	}
	var ids []int64
	for _, m := range s.messages {
		if _, read := m.reads[reader]; read || (len(want) > 0 && !want[m.ID]) {
			continue
		}
		ids = append(ids, m.ID)
	}
	if len(ids) > 0 && s.db != nil {
		if err := s.db.saveReads(reader, rec, ids); err != nil {
			s.logf("保存公告已读记录失败: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
			return
		}
	}
	for _, m := range s.messages {
		for _, id := range ids {
			if m.ID == id {
				m.reads[reader] = rec
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleLinks 返回同账号设备之间的连接情况（来自各设备最近一次上报），用于客户端的延迟检测页面。
func (s *Server) handleLinks(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	self := s.deviceByTokenLocked(r)
	if self == nil {
		writeErr(w, http.StatusUnauthorized, "登录已失效")
		return
	}
	resp := protocol.LinksResponse{Devices: []protocol.Node{}, Links: []protocol.LinkStatus{}}
	mine := map[string]*deviceRec{} // NodeKey 字符串 -> 设备
	for _, d := range s.devices {
		if d.User == self.User {
			mine[d.NodeKey.String()] = d
			n := s.nodeLocked(d)
			n.Endpoints, n.Session = nil, "" // 对检测页面没用，也不必暴露
			resp.Devices = append(resp.Devices, n)
		}
	}
	sort.Slice(resp.Devices, func(i, j int) bool { return resp.Devices[i].IP.Less(resp.Devices[j].IP) })
	for _, d := range mine {
		rep := s.reports[d.NodeKey]
		if rep == nil || !s.online[d.NodeKey] {
			continue
		}
		relayName := s.relayNameLocked(rep.HomeRelay)
		for _, p := range rep.Peers {
			to := mine[p.NodeKey.String()]
			if to == nil || to == d {
				continue
			}
			ls := protocol.LinkStatus{From: d.ID, To: to.ID, Direct: p.Direct, LAN: p.LAN, Idle: p.Idle,
				LatencyMs: p.LatencyMs, LossPct: p.LossPct, Updated: rep.Time}
			if !p.Direct {
				ls.Relay = relayName
			}
			resp.Links = append(resp.Links, ls)
		}
	}
	sort.Slice(resp.Links, func(i, j int) bool {
		if resp.Links[i].From != resp.Links[j].From {
			return resp.Links[i].From < resp.Links[j].From
		}
		return resp.Links[i].To < resp.Links[j].To
	})
	writeJSON(w, http.StatusOK, resp)
}

// ---------- 管理后台 ----------

type adminMessage struct {
	ID      int64     `json:"id"`
	Kind    string    `json:"kind"`
	Title   string    `json:"title"`
	Body    string    `json:"body"`
	Author  string    `json:"author"`
	Created time.Time `json:"created"`
	Reads   int       `json:"reads"` // 已读的机器数
}

// machinesLocked 返回所有设备按机器去重后的数量（公告的送达统计、概览中的设备统计）。
func (s *Server) machinesLocked() int {
	seen := map[string]bool{}
	for _, d := range s.devices {
		seen[readerOf(d)] = true
	}
	return len(seen)
}

func (s *Server) adminListMessages(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []adminMessage{}
	for i := len(s.messages) - 1; i >= 0; i-- {
		m := s.messages[i]
		out = append(out, adminMessage{ID: m.ID, Kind: m.Kind, Title: m.Title, Body: m.Body, Author: m.Author, Created: m.Created, Reads: len(m.reads)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": out, "machines": s.machinesLocked()})
}

type messageInput struct {
	Kind  *string `json:"kind"`
	Title *string `json:"title"`
	Body  *string `json:"body"`
}

func (in *messageInput) validate() string {
	if in.Kind != nil && *in.Kind != protocol.MessagePopup && *in.Kind != protocol.MessageNotice {
		return "类型只能是强制公告（popup）或普通消息（notice）"
	}
	if in.Title != nil {
		*in.Title = strings.TrimSpace(*in.Title)
		if *in.Title == "" || len([]rune(*in.Title)) > maxMessageTitle {
			return fmt.Sprintf("标题不能为空，最多 %d 个字", maxMessageTitle)
		}
	}
	if in.Body != nil {
		*in.Body = strings.TrimSpace(strings.ReplaceAll(*in.Body, "\r\n", "\n"))
		if len([]rune(*in.Body)) > maxMessageBody {
			return fmt.Sprintf("内容最多 %d 个字", maxMessageBody)
		}
	}
	return ""
}

func (s *Server) adminCreateMessage(w http.ResponseWriter, r *http.Request, admin string) {
	var in messageInput
	if !decodeAdmin(w, r, &in) {
		return
	}
	if in.Kind == nil || in.Title == nil {
		writeErr(w, http.StatusBadRequest, "请选择类型并填写标题")
		return
	}
	if in.Body == nil {
		in.Body = new(string)
	}
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &messageRec{Kind: *in.Kind, Title: *in.Title, Body: *in.Body, Author: admin, Created: time.Now(), reads: map[string]readRec{}}
	for _, x := range s.messages {
		m.ID = max(m.ID, x.ID)
	}
	m.ID++
	if s.db != nil {
		if err := s.db.saveMessage(m); err != nil {
			s.logf("保存公告失败: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
			return
		}
	}
	s.messages = append(s.messages, m)
	kind := "普通消息"
	if m.Kind == protocol.MessagePopup {
		kind = "强制公告"
	}
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 发布了%s：%s", admin, kind, m.Title))
	writeJSON(w, http.StatusCreated, adminMessage{ID: m.ID, Kind: m.Kind, Title: m.Title, Body: m.Body, Author: m.Author, Created: m.Created})
}

func (s *Server) messageByPathLocked(w http.ResponseWriter, r *http.Request) (int, *messageRec) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	for i, m := range s.messages {
		if m.ID == id {
			return i, m
		}
	}
	writeErr(w, http.StatusNotFound, "公告不存在")
	return -1, nil
}

// adminUpdateMessage 修改公告。已读记录保留：改错字不必让所有人再看一遍。
func (s *Server) adminUpdateMessage(w http.ResponseWriter, r *http.Request, admin string) {
	var in messageInput
	if !decodeAdmin(w, r, &in) {
		return
	}
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, m := s.messageByPathLocked(w, r)
	if m == nil {
		return
	}
	next := *m
	if in.Kind != nil {
		next.Kind = *in.Kind
	}
	if in.Title != nil {
		next.Title = *in.Title
	}
	if in.Body != nil {
		next.Body = *in.Body
	}
	if s.db != nil {
		if err := s.db.saveMessage(&next); err != nil {
			s.logf("保存公告失败: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
			return
		}
	}
	*m = next
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 修改了公告：%s", admin, m.Title))
	writeJSON(w, http.StatusOK, adminMessage{ID: m.ID, Kind: m.Kind, Title: m.Title, Body: m.Body, Author: m.Author, Created: m.Created, Reads: len(m.reads)})
}

func (s *Server) adminDeleteMessage(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, m := s.messageByPathLocked(w, r)
	if m == nil {
		return
	}
	if s.db != nil {
		if err := s.db.deleteMessage(m.ID); err != nil {
			s.logf("删除公告失败: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "服务器暂时无法保存数据，请稍后重试")
			return
		}
	}
	s.messages = append(s.messages[:i], s.messages[i+1:]...)
	s.eventLocked("admin", admin, fmt.Sprintf("管理员 %s 删除了公告：%s", admin, m.Title))
	w.WriteHeader(http.StatusNoContent)
}
