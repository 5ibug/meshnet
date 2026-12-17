package control

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// rateLimiter 是按键（通常是来源地址）计数的令牌桶。调用方持有 s.mu。
type rateLimiter struct {
	every   time.Duration // 每隔多久补充一个令牌
	burst   float64       // 桶容量
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

// maxLimiterKeys 限制令牌桶表的大小：超过时先清掉已经补满的桶（它们和不存在等价）。
const maxLimiterKeys = 50000

func (l *rateLimiter) allow(k string, now time.Time) bool {
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	b := l.buckets[k]
	if b == nil {
		if len(l.buckets) >= maxLimiterKeys {
			l.prune(now)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[k] = b
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.last))/float64(l.every))
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (l *rateLimiter) prune(now time.Time) {
	full := time.Duration(l.burst * float64(l.every))
	for k, b := range l.buckets {
		if now.Sub(b.last) >= full {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) >= maxLimiterKeys {
		clear(l.buckets) // 仍然太多（大量来源同时活跃）：宁可放过，也不能无限占内存
	}
}

// clientIP 返回请求的真实来源地址，用于频率限制和登录锁定。
//
// 经 CDN 回源时，TCP 对端是 CDN 节点，真实地址要从请求头取：
//   - 配置了 Options.ClientIPHeader（如阿里云 ESA 的 Ali-Real-Client-Ip）且请求带有该头时，以它为准；
//     这个头由 CDN 边缘节点写入，客户端无法伪造（前提是源站只允许 CDN 回源访问）。
//   - 否则取 X-Forwarded-For 的最后一项：那是离源站最近的代理追加的地址，
//     而第一项可以由客户端随意填写。
//   - 都没有时用 TCP 对端地址。
func (s *Server) clientIP(r *http.Request) string {
	if h := s.opts.ClientIPHeader; h != "" {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			if a, err := netip.ParseAddr(v); err == nil {
				return a.Unmap().String()
			}
		}
	}
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		last := xff[len(xff)-1]
		if i := strings.LastIndexByte(last, ','); i >= 0 {
			last = last[i+1:]
		}
		if a, err := netip.ParseAddr(strings.TrimSpace(last)); err == nil {
			return a.Unmap().String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
