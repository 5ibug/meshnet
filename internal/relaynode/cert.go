package relaynode

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relay"
)

const (
	certValidity = 365 * 24 * time.Hour
	// 剩余有效期不足这么久时重新签发（沿用同一把私钥，指纹不变）。
	certRenewBefore = 30 * 24 * time.Hour
	keyFileName     = "tls.key"
)

// certManager 管理节点的 TLS 证书。
//
// 默认使用自签证书：私钥保存在状态目录中长期不变，证书按节点地址签发并在到期前自动续签。
// 客户端只校验公钥指纹（由控制服务器下发），所以不需要证书机构、不需要开放 80 / 443 端口。
// 也可以指定证书文件（例如用 certbot 申请的证书），文件更新后自动重新加载。
type certManager struct {
	stateDir          string
	certFile, keyFile string
	now               func() time.Time

	mu      sync.Mutex
	key     crypto.Signer
	cert    *tls.Certificate
	leaf    *x509.Certificate
	host    string
	fileMod time.Time
}

func (cm *certManager) mode() string {
	if cm.certFile != "" {
		return "file"
	}
	return "self-signed"
}

// getCertificate 供 tls.Config 使用：不论客户端请求哪个域名（或直接用 IP 访问）都返回同一张证书。
func (cm *certManager) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.cert == nil {
		return nil, errors.New("证书尚未就绪")
	}
	return cm.cert, nil
}

// ensure 确保证书可用：首次调用时加载或生成；地址变化或快到期时重新签发；证书文件更新时重新加载。
func (cm *certManager) ensure(host string) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.certFile != "" {
		return cm.loadFilesLocked()
	}
	if cm.key == nil {
		k, err := cm.loadKey()
		if err != nil {
			return err
		}
		cm.key = k
	}
	if cm.leaf != nil && cm.host == host && cm.leaf.NotAfter.Sub(cm.now()) > certRenewBefore {
		return nil
	}
	return cm.issueLocked(host)
}

func (cm *certManager) loadFilesLocked() error {
	fi, err := os.Stat(cm.certFile)
	if err != nil {
		return err
	}
	if cm.cert != nil && fi.ModTime().Equal(cm.fileMod) {
		return nil
	}
	c, err := tls.LoadX509KeyPair(cm.certFile, cm.keyFile)
	if err != nil {
		return fmt.Errorf("加载证书文件失败: %w", err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return err
	}
	c.Leaf = leaf
	cm.cert, cm.leaf, cm.fileMod = &c, leaf, fi.ModTime()
	return nil
}

// loadKey 读取状态目录中的私钥，没有时生成并保存。状态目录为空时只在内存中生成（测试用）。
func (cm *certManager) loadKey() (crypto.Signer, error) {
	var path string
	if cm.stateDir != "" {
		path = filepath.Join(cm.stateDir, keyFileName)
		if b, err := os.ReadFile(path); err == nil {
			blk, _ := pem.Decode(b)
			if blk == nil {
				return nil, fmt.Errorf("私钥文件 %s 格式错误", path)
			}
			k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
			if err != nil {
				return nil, fmt.Errorf("私钥文件 %s 格式错误: %w", path, err)
			}
			s, ok := k.(crypto.Signer)
			if !ok {
				return nil, fmt.Errorf("私钥文件 %s 类型不支持", path)
			}
			return s, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	if path != "" {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(cm.stateDir, 0o700); err != nil {
			return nil, err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, err
		}
	}
	return k, nil
}

func (cm *certManager) issueLocked(host string) error {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	now := cm.now()
	name := host
	if name == "" {
		name = "meshrelay"
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name, Organization: []string{"MeshNet relay"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else if host != "" {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, cm.key.Public(), cm.key)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	cm.cert = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: cm.key, Leaf: leaf}
	cm.leaf, cm.host = leaf, host
	return nil
}

func (cm *certManager) status() *protocol.RelayTLSStatus {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.leaf == nil {
		return nil
	}
	st := &protocol.RelayTLSStatus{Mode: cm.mode(), Pin: relay.CertPin(cm.leaf), NotBefore: cm.leaf.NotBefore, NotAfter: cm.leaf.NotAfter}
	st.Names = append(st.Names, cm.leaf.DNSNames...)
	for _, ip := range cm.leaf.IPAddresses {
		st.Names = append(st.Names, ip.String())
	}
	return st
}
