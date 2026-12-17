// Package update 实现版本号比较和新版本检查（服务端发布、客户端检查共用）。
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Info 是服务端发布的最新版本，客户端据此提示更新。
type Info struct {
	Version     string    `json:"version"`
	Notes       string    `json:"notes,omitempty"`
	Force       bool      `json:"force,omitempty"` // 重要更新：客户端不提供“跳过此版本”
	PublishedAt time.Time `json:"published_at"`
	// URL 是本平台安装包的下载地址；该版本没有本平台的安装包时为空，此时打开 PageURL。
	URL      string `json:"url,omitempty"`
	FileName string `json:"file_name,omitempty"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	PageURL  string `json:"page_url"`
}

// Platform 返回本机平台标识，如 "darwin-arm64"、"windows-amd64"。
func Platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

type semver struct {
	n   [3]int
	pre string
}

func parse(v string) (semver, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	var s semver
	core, pre, hasPre := strings.Cut(v, "-")
	if hasPre {
		if !validPre(pre) {
			return s, false
		}
		s.pre = pre
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return s, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" || (len(p) > 1 && p[0] == '0') {
			return s, false
		}
		s.n[i] = n
	}
	return s, true
}

// validPre 检查预发布段：以 '.' 分隔的非空标识符，只能含字母、数字和 '-'（语义化版本的规定）。
// 版本号会用作目录名和网址的一部分，不能出现 '/'、'..' 之类的字符。
func validPre(pre string) bool {
	if pre == "" || len(pre) > 64 {
		return false
	}
	for _, id := range strings.Split(pre, ".") {
		if id == "" {
			return false
		}
		for _, c := range id {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
				return false
			}
		}
	}
	return true
}

// Valid 判断 v 是否是合法的版本号（1.2.3 或 1.2.3-beta.1，可带前缀 v）。
func Valid(v string) bool {
	_, ok := parse(v)
	return ok
}

// Compare 比较两个版本号：a < b 返回 -1，相等返回 0，a > b 返回 1。不合法的版本号视为最旧。
func Compare(a, b string) int {
	sa, oka := parse(a)
	sb, okb := parse(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := range 3 {
		if sa.n[i] != sb.n[i] {
			if sa.n[i] < sb.n[i] {
				return -1
			}
			return 1
		}
	}
	return comparePre(sa.pre, sb.pre)
}

// comparePre 按语义化版本规则比较预发布标识：没有预发布标识的版本更新。
func comparePre(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}
	fa, fb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(fa) && i < len(fb); i++ {
		if fa[i] == fb[i] {
			continue
		}
		na, ea := strconv.Atoi(fa[i])
		nb, eb := strconv.Atoi(fb[i])
		switch {
		case ea == nil && eb == nil:
			if na < nb {
				return -1
			}
			return 1
		case ea == nil:
			return -1
		case eb == nil:
			return 1
		case fa[i] < fb[i]:
			return -1
		default:
			return 1
		}
	}
	switch {
	case len(fa) < len(fb):
		return -1
	case len(fa) > len(fb):
		return 1
	}
	return 0
}

// ErrDevBuild 表示当前是开发版本（版本号不是正式版本号），不检查更新。
var ErrDevBuild = errors.New("开发版本不检查更新")

// Check 向服务端查询最新版本。有比 current 更新的版本时返回它，否则返回 nil。
func Check(ctx context.Context, server, current string) (*Info, error) {
	if !Valid(current) {
		return nil, ErrDevBuild
	}
	info, err := Latest(ctx, server, current)
	if err != nil || info == nil || Compare(info.Version, current) <= 0 {
		return nil, err
	}
	return info, nil
}

// Latest 查询服务端发布的最新版本（不与本机版本比较）。服务端还没有发布任何版本时返回 nil。
func Latest(ctx context.Context, server, current string) (*Info, error) {
	q := url.Values{"platform": {Platform()}, "current": {current}}
	u := strings.TrimRight(server, "/") + "/api/release/latest?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "MeshNet/"+current)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent, http.StatusNotFound:
		return nil, nil
	default:
		return nil, fmt.Errorf("检查更新失败：服务器返回 %s", resp.Status)
	}
	var info Info
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("检查更新失败：%w", err)
	}
	if !Valid(info.Version) {
		return nil, fmt.Errorf("检查更新失败：服务器返回的版本号无效 %q", info.Version)
	}
	return &info, nil
}
