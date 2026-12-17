package protocol

import "time"

// 公告（消息中心）：管理员在后台发布，客户端用设备令牌拉取。
//
//	GET  /api/messages        返回全部公告和本机的已读状态（MessagesResponse）
//	POST /api/messages/read   标记已读（MessagesReadRequest）
//
// 已读状态按机器记录（ReportRequest / RegisterRequest 中的 MachineID），同一台电脑重装客户端、
// 重新登录也不会再次弹出。客户端没有上报机器标识时按设备记录。

const (
	// MessagePopup 是强制公告：客户端第一次拿到未读的强制公告时弹窗显示，用户确认后标记已读。
	MessagePopup = "popup"
	// MessageNotice 是普通消息：只在消息中心列表中显示（带未读标记）。
	MessageNotice = "notice"
)

type Message struct {
	ID    int64     `json:"id"`
	Kind  string    `json:"kind"` // MessagePopup 或 MessageNotice
	Title string    `json:"title"`
	Body  string    `json:"body"` // 纯文本，可以换行
	Time  time.Time `json:"time"` // 发布时间
	Read  bool      `json:"read"`
}

type MessagesResponse struct {
	Messages []Message `json:"messages"` // 新的在前
	Unread   int       `json:"unread"`
}

// MessagesReadRequest 标记公告已读；IDs 为空表示全部标记已读。
type MessagesReadRequest struct {
	IDs []int64 `json:"ids,omitempty"`
}

// FeedbackURL 是问题反馈地址（各客户端的“问题反馈”入口）。
const FeedbackURL = "https://github.com/5ibug/meshnet/issues"

// 连接状态（延迟检测）：GET /api/links 返回同账号设备之间的连接情况，来自各设备最近一次上报。
// 本机到其他设备的延迟由客户端实时测量（见客户端的 /ping 本地接口），
// 其他设备之间（如 B → C）的情况由服务器转发 B 上报的数据。

type LinkStatus struct {
	From      string    `json:"from"` // 测量方设备 ID
	To        string    `json:"to"`   // 对端设备 ID
	Direct    bool      `json:"direct"`
	LAN       bool      `json:"lan,omitempty"`
	Idle      bool      `json:"idle,omitempty"` // 最近没有流量，延迟是上一次测得的
	LatencyMs float64   `json:"latency_ms,omitempty"`
	LossPct   float64   `json:"loss_pct,omitempty"`
	Relay     string    `json:"relay,omitempty"` // 走中继时经过的中继名称
	Updated   time.Time `json:"updated"`         // 测量方上报的时间
}

type LinksResponse struct {
	Devices []Node       `json:"devices"` // 同账号的全部设备（含本机）
	Links   []LinkStatus `json:"links"`
}
