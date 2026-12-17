package client

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
)

// 消息中心：客户端连接期间定期拉取公告，状态中给出未读数和待弹出的强制公告；
// 界面弹出强制公告、用户确认后调用 MarkRead，服务器按机器记录已读，之后不再弹出。

const messagesInterval = 15 * time.Minute

type messageCache struct {
	mu   sync.Mutex
	resp *protocol.MessagesResponse
}

// messageLoop 在引擎运行期间拉取公告：启动时一次，之后每 15 分钟（界面打开消息中心、标记已读时另外刷新）。
func (e *engine) messageLoop(ctx context.Context, st *State) {
	for {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		resp, err := FetchMessages(rctx, st.Server, st.Token)
		cancel()
		var se *statusError
		switch {
		case err == nil:
			e.setMessages(resp)
		case errors.As(err, &se) && se.code == http.StatusNotFound:
			e.setMessages(&protocol.MessagesResponse{Messages: []protocol.Message{}}) // 服务器版本较旧，没有公告功能
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(messagesInterval):
		}
	}
}

func (e *engine) setMessages(r *protocol.MessagesResponse) {
	e.msgs.mu.Lock()
	e.msgs.resp = r
	e.msgs.mu.Unlock()
}

// fillMessages 把未读数与待弹出的强制公告写入状态。
func (e *engine) fillMessages(s *Status) {
	e.msgs.mu.Lock()
	defer e.msgs.mu.Unlock()
	if e.msgs.resp == nil {
		return
	}
	s.Unread = e.msgs.resp.Unread
	for _, m := range e.msgs.resp.Messages {
		if m.Kind == protocol.MessagePopup && !m.Read {
			s.Popups = append(s.Popups, m)
		}
	}
}

// Messages 获取公告列表（同时刷新状态中的未读数）。
func (b *Backend) Messages(ctx context.Context) (*protocol.MessagesResponse, error) {
	st, err := b.loggedIn()
	if err != nil {
		return nil, err
	}
	resp, err := FetchMessages(ctx, st.Server, st.Token)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return nil, errors.New("服务器版本较旧，不支持消息中心")
	}
	if err != nil {
		return nil, err
	}
	if e := b.engine(); e != nil {
		e.setMessages(resp)
	}
	return resp, nil
}

// MarkRead 把公告标记为已读（ids 为空表示全部），返回最新的公告列表。
func (b *Backend) MarkRead(ctx context.Context, ids []int64) (*protocol.MessagesResponse, error) {
	st, err := b.loggedIn()
	if err != nil {
		return nil, err
	}
	if err := MarkMessagesRead(ctx, st.Server, st.Token, ids); err != nil {
		return nil, err
	}
	return b.Messages(ctx)
}

// Links 获取同账号设备之间的连接情况（其他设备上报的数据）。
func (b *Backend) Links(ctx context.Context) (*protocol.LinksResponse, error) {
	st, err := b.loggedIn()
	if err != nil {
		return nil, err
	}
	return FetchLinks(ctx, st.Server, st.Token)
}

// Ping 检测本机到对端（设备名、域名或虚拟 IP）的延迟与连接方式。
func (b *Backend) Ping(ctx context.Context, peer string, count int) (*PingResult, error) {
	e := b.engine()
	if e == nil {
		return nil, errors.New("还没有连接")
	}
	return e.Ping(ctx, peer, count)
}

func (b *Backend) engine() *engine {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.eng
}

func (b *Backend) loggedIn() (*State, error) {
	st, err := LoadState(b.o.StatePath)
	if err != nil {
		return nil, err
	}
	if st.Token == "" {
		return nil, errors.New("本设备尚未登录")
	}
	return st, nil
}
