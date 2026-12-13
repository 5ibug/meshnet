package client

import (
	"slices"
	"testing"

	"github.com/5ibug/meshnet/internal/protocol"
)

func TestRelaySTUNServers(t *testing.T) {
	got := relaySTUNServers([]protocol.RelayRegion{
		{ID: 1, Name: "主服务器"}, // 区域 1 没有 STUN
		{ID: 2, URL: "https://hk.example.com:8443", STUNPort: 3478},
		{ID: 3, URL: "https://[2001:db8::1]:8443", STUNPort: 13478},
		{ID: 4, URL: "https://sg.example.com", STUNPort: 0}, // 不提供
		{ID: 5, URL: "::bad", STUNPort: 3478},
	})
	want := []string{"hk.example.com:3478", "[2001:db8::1]:13478"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
