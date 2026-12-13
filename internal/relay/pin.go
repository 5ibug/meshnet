package relay

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/http"
)

// PinPrefix 是证书公钥指纹的前缀。
const PinPrefix = "sha256/"

// CertPin 返回证书公钥的指纹："sha256/" + base64(SHA-256(SubjectPublicKeyInfo))。
// 用公钥而不是整张证书计算：节点续期证书时沿用同一把私钥，指纹保持不变。
func CertPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return PinPrefix + base64.StdEncoding.EncodeToString(sum[:])
}

// ErrPinMismatch 表示中继节点的证书与控制服务器下发的指纹不符（可能被劫持，或节点换了密钥还没同步）。
var ErrPinMismatch = errors.New("中继节点证书指纹不符")

// PinnedTLSConfig 返回只信任指定公钥指纹的 TLS 配置（不按证书机构和域名校验）。
func PinnedTLSConfig(serverName, pin string) *tls.Config {
	return &tls.Config{
		ServerName: serverName,
		// 证书链和域名不校验，改由 VerifyConnection 比对指纹
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || CertPin(cs.PeerCertificates[0]) != pin {
				return ErrPinMismatch
			}
			return nil
		},
		NextProtos: []string{"http/1.1"},
		MinVersion: tls.VersionTLS12,
	}
}

// probeClient 返回测量延迟用的 HTTP 客户端：有指纹时只认该指纹。
// 每次测量用独立的连接池（用完关闭），不影响其他请求复用的连接。
func probeClient(serverName, pin string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if pin != "" {
		tr.TLSClientConfig = PinnedTLSConfig(serverName, pin)
		tr.ForceAttemptHTTP2 = false
	}
	return &http.Client{Timeout: probeTimeout, Transport: tr}
}
