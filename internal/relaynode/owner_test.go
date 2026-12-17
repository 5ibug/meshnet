package relaynode

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/relay"
)

// 用户自建的节点只接受所属账号的票据；公共节点接受所有账号。
func TestOwnerOnlyAuth(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := key.NewPrivate()
	now := time.Now()
	ticket := func(user string) string {
		return relay.SignTicket(priv, relay.Ticket{NodeKey: k.Public(), User: user, Issued: now.Unix(), Expires: now.Add(time.Hour).Unix()})
	}
	n := &Node{ticketKey: pub, revoked: map[key.Public]time.Time{}}
	for _, u := range []string{"alice", "bob"} {
		if _, ok := n.auth(ticket(u)); !ok {
			t.Fatalf("公共节点拒绝了 %s", u)
		}
	}
	n.onlyUser = "alice"
	if id, ok := n.auth(ticket("alice")); !ok || id.User != "alice" {
		t.Fatalf("自建节点拒绝了所属账号: %+v %v", id, ok)
	}
	if _, ok := n.auth(ticket("bob")); ok {
		t.Fatal("自建节点接受了其他账号的票据")
	}
}
