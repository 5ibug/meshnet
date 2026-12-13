package client

import (
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
)

// 应用失败的网络地图按 5 秒起翻倍、最长 5 分钟的间隔重试；收到新地图后重试新的；成功后清空。
func TestApplyRetry(t *testing.T) {
	var r applyRetry
	now := time.Unix(1000, 0)
	if r.due(now) != nil {
		t.Fatal("没有失败时不应重试")
	}
	if _, ok := r.at(); ok {
		t.Fatal("没有失败时不应有重试时间")
	}
	a, b := &protocol.NetMap{Version: 1}, &protocol.NetMap{Version: 2}
	if w := r.failed(a, now); w != 5*time.Second {
		t.Fatalf("第一次重试间隔应为 5s，实际 %v", w)
	}
	if r.due(now.Add(4*time.Second)) != nil || r.due(now.Add(5*time.Second)) != a {
		t.Fatal("应在 5 秒后重试同一份配置")
	}
	if at, ok := r.at(); !ok || !at.Equal(now.Add(5*time.Second)) {
		t.Fatalf("重试时间不对: %v %v", at, ok)
	}
	if w := r.failed(b, now); w != 10*time.Second || r.due(now.Add(10*time.Second)) != b {
		t.Fatalf("再次失败应翻倍并改为重试新配置，实际间隔 %v", w)
	}
	for range 10 {
		r.failed(b, now)
	}
	if r.wait != 5*time.Minute {
		t.Fatalf("重试间隔最长 5 分钟，实际 %v", r.wait)
	}
	r.succeeded()
	if r.due(now.Add(time.Hour)) != nil {
		t.Fatal("成功后不应再重试")
	}
	if w := r.failed(a, now); w != 5*time.Second {
		t.Fatalf("成功后再次失败应从 5 秒重新开始，实际 %v", w)
	}
}
