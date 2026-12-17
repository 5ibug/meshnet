package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
)

// ErrUnauthorized 表示设备令牌失效（被注销或服务器数据被清空），需要重新登录。
var ErrUnauthorized = errors.New("登录已失效，请重新登录")

// errRemoved 是向控制面确认令牌已失效（已清除本地令牌）后 Run 返回的错误。
// errReconfigure 是本机虚拟 IP 或网段变化、需要重新创建虚拟网卡时 Run 返回的错误（Backend 立即重连）。
var errReconfigure = errors.New("虚拟 IP 已变化，需要重新连接")

var errRemoved = fmt.Errorf("%w（本设备可能已在网页上被移除）", ErrUnauthorized)

var httpClient = &http.Client{Timeout: 45 * time.Second} // 大于服务端长轮询的 25 秒

func Register(ctx context.Context, server string, req protocol.RegisterRequest) (*protocol.RegisterResponse, error) {
	body, _ := json.Marshal(req)
	var resp protocol.RegisterResponse
	err := doJSON(ctx, "POST", server, "/api/register", "", bytes.NewReader(body), &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// AuthStart 发起浏览器授权登录。
func AuthStart(ctx context.Context, server string, req protocol.AuthStartRequest) (*protocol.AuthStartResponse, error) {
	body, _ := json.Marshal(req)
	var resp protocol.AuthStartResponse
	if err := doJSON(ctx, "POST", server, "/api/auth/start", "", bytes.NewReader(body), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

var (
	errAuthPending = errors.New("等待批准")
	// ErrAuthDenied 表示用户在网页上拒绝了这次登录。
	ErrAuthDenied = errors.New("登录请求已被拒绝")
	// ErrAuthExpired 表示授权码已过期或无效。
	ErrAuthExpired = errors.New("授权码已过期，请重新运行登录")
)

// AuthPoll 查询浏览器授权结果：尚未批准时返回 errAuthPending。
func AuthPoll(ctx context.Context, server string, req protocol.AuthPollRequest) (*protocol.RegisterResponse, error) {
	body, _ := json.Marshal(req)
	var resp protocol.RegisterResponse
	err := doJSON(ctx, "POST", server, "/api/auth/poll", "", bytes.NewReader(body), &resp)
	var se *statusError
	if errors.As(err, &se) {
		switch se.code {
		case http.StatusAccepted:
			return nil, errAuthPending
		case http.StatusForbidden:
			if se.msg != "" && se.msg != ErrAuthDenied.Error() {
				return nil, fmt.Errorf("%w：%s", ErrAuthDenied, se.msg)
			}
			return nil, ErrAuthDenied
		case http.StatusGone:
			return nil, ErrAuthExpired
		}
	}
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// FetchNetMap 获取网络地图。since 与服务器当前版本相同时，服务器会挂起直到网络变化（长轮询）；
// 超时无变化返回 (nil, nil)。
func FetchNetMap(ctx context.Context, server, token string, since int64) (*protocol.NetMap, error) {
	var nm protocol.NetMap
	path := "/api/netmap?since=" + strconv.FormatInt(since, 10)
	err := doJSON(ctx, "GET", server, path, token, nil, &nm)
	if errors.Is(err, errNoContent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &nm, nil
}

// Report 上报本机候选地址与到各对端的连接方式。
func Report(ctx context.Context, server, token string, req protocol.ReportRequest) error {
	body, _ := json.Marshal(req)
	err := doJSON(ctx, "POST", server, "/api/report", token, bytes.NewReader(body), nil)
	if errors.Is(err, errNoContent) {
		return nil
	}
	return err
}

// RelayTicket 申请连接独立中继节点用的票据。
func RelayTicket(ctx context.Context, server, token string) (*protocol.RelayTicketResponse, error) {
	var resp protocol.RelayTicketResponse
	if err := doJSON(ctx, "POST", server, "/api/relay-ticket", token, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func Logout(ctx context.Context, server, token string) error {
	err := doJSON(ctx, "DELETE", server, "/api/device", token, nil, nil)
	if errors.Is(err, errNoContent) {
		return nil
	}
	return err
}

var errNoContent = errors.New("no content")

// statusError 是服务器返回的非 200 响应。
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return "服务器返回错误: " + e.msg }

func doJSON(ctx context.Context, method, server, path, token string, body *bytes.Reader, out any) error {
	u, err := url.Parse(server)
	if err != nil {
		return err
	}
	ref, _ := url.Parse(path)
	var req *http.Request
	if body != nil {
		req, err = http.NewRequestWithContext(ctx, method, u.ResolveReference(ref).String(), body)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u.ResolveReference(ref).String(), nil)
	}
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return errNoContent
	case resp.StatusCode == http.StatusUnauthorized && token != "":
		return ErrUnauthorized
	case resp.StatusCode != http.StatusOK:
		var e protocol.ErrorResponse
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return &statusError{code: resp.StatusCode, msg: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// FetchMessages 获取公告列表与本机的已读状态。
func FetchMessages(ctx context.Context, server, token string) (*protocol.MessagesResponse, error) {
	var resp protocol.MessagesResponse
	if err := doJSON(ctx, "GET", server, "/api/messages", token, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// MarkMessagesRead 把公告标记为已读（ids 为空表示全部）。
func MarkMessagesRead(ctx context.Context, server, token string, ids []int64) error {
	body, _ := json.Marshal(protocol.MessagesReadRequest{IDs: ids})
	err := doJSON(ctx, "POST", server, "/api/messages/read", token, bytes.NewReader(body), nil)
	if errors.Is(err, errNoContent) {
		return nil
	}
	return err
}

// FetchLinks 获取同账号设备之间的连接情况（各设备最近一次上报）。
func FetchLinks(ctx context.Context, server, token string) (*protocol.LinksResponse, error) {
	var resp protocol.LinksResponse
	if err := doJSON(ctx, "GET", server, "/api/links", token, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
