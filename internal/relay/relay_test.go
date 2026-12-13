package relay

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/key"
)

func mustKey(t *testing.T) key.Public {
	k, err := key.NewPrivate()
	if err != nil {
		t.Fatal(err)
	}
	return k.Public()
}

// 中继只允许同一账号内的设备互相转发。
func TestRelayACL(t *testing.T) {
	a, b, c := mustKey(t), mustKey(t), mustKey(t)
	tokens := map[string]struct {
		k    key.Public
		user string
	}{"ta": {a, "alice"}, "tb": {b, "alice"}, "tc": {c, "carol"}}
	srv := &Server{Auth: func(tok string) (Identity, bool) {
		v, ok := tokens[tok]
		return Identity{Key: v.k, User: v.user}, ok
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nop := func(string, ...any) {}
	ca, cb, cc := NewClient(ts.URL, "ta", "", nop), NewClient(ts.URL, "tb", "", nop), NewClient(ts.URL, "tc", "", nop)
	for _, cl := range []*Client{ca, cb, cc} {
		go cl.Run(ctx)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !(ca.Connected() && cb.Connected() && cc.Connected()) {
		if time.Now().After(deadline) {
			t.Fatal("连接中继超时")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 同账号：a → b 能收到
	if err := ca.Send(b, []byte("hi bob")); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-cb.Recv():
		if p.Src != a || string(p.Data) != "hi bob" {
			t.Fatalf("收到错误的包: %+v", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("同账号设备未收到包")
	}

	// 跨账号：c → a 被丢弃
	cc.Send(a, []byte("let me in"))
	select {
	case p := <-ca.Recv():
		t.Fatalf("跨账号的包不应被转发: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}

	// 错误令牌被拒绝
	bad := NewClient(ts.URL, "bad", "", nop)
	if err := bad.Run(ctx); err != ErrUnauthorized {
		t.Fatalf("期望 ErrUnauthorized，实际 %v", err)
	}
}
