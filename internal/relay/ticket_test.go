package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestTicket(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	k := mustKey(t)
	now := time.Now()
	tk := Ticket{NodeKey: k, User: "alice", Issued: now.Unix(), Expires: now.Add(time.Hour).Unix()}
	s := SignTicket(priv, tk)

	got, err := VerifyTicket(pub, s, now)
	if err != nil || got != tk {
		t.Fatalf("验证失败: %v %+v", err, got)
	}
	if _, err := VerifyTicket(pub, s, now.Add(2*time.Hour)); err != ErrTicketExpired {
		t.Fatalf("过期票据: %v", err)
	}
	// 其他密钥签的票据
	pub2, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := VerifyTicket(pub2, s, now); err != ErrTicketInvalid {
		t.Fatalf("错误公钥: %v", err)
	}
	// 篡改内容（改账号）
	payload, sig, _ := strings.Cut(strings.TrimPrefix(s, ticketPrefix), ".")
	b, _ := base64.RawURLEncoding.DecodeString(payload)
	forged := ticketPrefix + base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(b), "alice", "carol", 1))) + "." + sig
	if _, err := VerifyTicket(pub, forged, now); err != ErrTicketInvalid {
		t.Fatalf("篡改的票据: %v", err)
	}
	// 设备令牌、空串、垃圾
	for _, bad := range []string{"", "abcdef0123", ticketPrefix, ticketPrefix + "x.y", s + "x"} {
		if _, err := VerifyTicket(pub, bad, now); err == nil {
			t.Fatalf("应拒绝 %q", bad)
		}
	}
	if _, err := ParseTicketKey(base64.StdEncoding.EncodeToString(pub)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseTicketKey("short"); err == nil {
		t.Fatal("应拒绝错误的公钥")
	}
}

func TestChooseHome(t *testing.T) {
	cases := []struct {
		cur  int
		lat  map[int]float64
		want int
	}{
		{1, map[int]float64{1: 200, 2: 40}, 2},         // 明显更快：切换
		{1, map[int]float64{1: 120, 2: 100}, 1},        // 只快 20ms 但不到 25%：不切换
		{1, map[int]float64{1: 30, 2: 12}, 2},          // 快 60% 且快 18ms：切换
		{1, map[int]float64{1: 20, 2: 8}, 1},           // 快 60% 但只快 12ms：不值得切换
		{2, map[int]float64{1: 50, 2: 55}, 2},          // 相近：保持
		{2, map[int]float64{1: 50}, 1},                 // 当前区域不可达：换到可达的
		{2, map[int]float64{}, 2},                      // 全部失败：保持
		{1, map[int]float64{1: 300, 2: 100, 3: 80}, 3}, // 选最快的
	}
	for i, c := range cases {
		if got := chooseHome(c.cur, c.lat); got != c.want {
			t.Errorf("#%d chooseHome(%d, %v) = %d，期望 %d", i, c.cur, c.lat, got, c.want)
		}
	}
}
