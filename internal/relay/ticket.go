package relay

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/key"
)

// Ticket 是控制服务器签发给设备、用于连接独立中继节点的票据。
// 中继节点只需要控制服务器的公钥就能离线验证，不必为每次连接询问控制服务器。
type Ticket struct {
	NodeKey key.Public `json:"k"`
	User    string     `json:"u"`
	Issued  int64      `json:"iat"` // Unix 秒
	Expires int64      `json:"exp"` // Unix 秒
}

// TicketTTL 是票据有效期。到期后中继节点断开连接，客户端换新票据重连。
const TicketTTL = 6 * time.Hour

var (
	ErrTicketInvalid = errors.New("中继票据无效")
	ErrTicketExpired = errors.New("中继票据已过期")
)

// ticketPrefix 区分票据和设备令牌（设备令牌是纯十六进制）。
const ticketPrefix = "t1."

// SignTicket 用控制服务器的私钥签发票据，返回可放进 Authorization: Bearer 的字符串。
func SignTicket(priv ed25519.PrivateKey, t Ticket) string {
	body, _ := json.Marshal(t)
	payload := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(priv, []byte(ticketPrefix+payload))
	return ticketPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// VerifyTicket 验证票据签名与有效期。
func VerifyTicket(pub ed25519.PublicKey, s string, now time.Time) (Ticket, error) {
	var t Ticket
	rest, ok := strings.CutPrefix(s, ticketPrefix)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return t, ErrTicketInvalid
	}
	payload, sigStr, ok := strings.Cut(rest, ".")
	if !ok {
		return t, ErrTicketInvalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil || !ed25519.Verify(pub, []byte(ticketPrefix+payload), sig) {
		return t, ErrTicketInvalid
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(body, &t) != nil || t.NodeKey.IsZero() || t.User == "" {
		return t, ErrTicketInvalid
	}
	if now.Unix() >= t.Expires {
		return t, ErrTicketExpired
	}
	return t, nil
}

// ParseTicketKey 解析 base64 编码的 Ed25519 公钥。
func ParseTicketKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("票据公钥格式错误")
	}
	return ed25519.PublicKey(b), nil
}
