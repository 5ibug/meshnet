// meshrelay 是 MeshNet 的独立中继节点：只转发设备之间的 WireGuard 密文，不保存任何账号数据。
//
// 节点由控制服务器的管理后台管理：在后台添加节点后，复制加入命令到节点服务器上执行即可，
// 安装脚本会下载本程序、用一次性令牌加入并注册为 systemd 服务。手动使用：
//
//	meshrelay join -server https://mesh.example.com -token <加入令牌>
//	meshrelay run
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/5ibug/meshnet/internal/protocol"
	"github.com/5ibug/meshnet/internal/relaynode"
)

// version 由 build.sh 通过 -ldflags "-X main.version=..." 写入。
var version = "dev"

const defaultConfig = "/etc/meshrelay/config.json"

func usage() {
	fmt.Fprintf(os.Stderr, `MeshNet 中继节点 %s

用法：
  meshrelay join -server <控制服务器地址> -token <加入令牌>   加入（令牌在管理后台"中继节点"页生成）
  meshrelay run                                              运行中继
  meshrelay version [--short]                                显示版本

一般不需要手动运行：在管理后台添加节点后，按页面上的加入命令安装即可。
`, version)
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "join":
		cmdJoin(os.Args[2:])
	case "run":
		cmdRun(os.Args[2:])
	case "version", "-version", "--version":
		if len(os.Args) > 2 && strings.TrimLeft(os.Args[2], "-") == "short" {
			fmt.Println(version)
		} else {
			fmt.Printf("meshrelay %s\n", version)
		}
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}

// ---------- join ----------

func cmdJoin(args []string) {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	server := fs.String("server", "", "控制服务器地址，如 https://mesh.example.com")
	token := fs.String("token", "", "管理后台生成的加入令牌")
	cfgPath := fs.String("config", defaultConfig, "配置文件路径")
	fs.Parse(args)
	if *server == "" || *token == "" {
		log.Fatal("需要 -server 和 -token")
	}
	host, _ := os.Hostname()
	cfg, err := relaynode.Join(context.Background(), *server, *token, host, version)
	if err != nil {
		log.Fatalf("加入失败: %v", err)
	}
	if err := saveConfig(*cfgPath, cfg); err != nil {
		log.Fatalf("保存配置失败: %v", err)
	}
	fmt.Printf("已加入 %s（节点 ID %d），配置保存在 %s\n", cfg.Server, cfg.ID, *cfgPath)
}

func saveConfig(path string, c relaynode.Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadConfig(path string) (relaynode.Config, error) {
	var c relaynode.Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.Server == "" || c.ID == 0 || c.Secret == "" {
		return c, errors.New("配置不完整，请重新加入")
	}
	return c, nil
}

// ---------- run ----------

func cmdRun(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfig, "配置文件路径")
	listen := fs.String("listen", "", "中继监听地址（默认：节点地址是 https 时为 :443，否则为地址中的端口或 :80）")
	httpAddr := fs.String("http", ":80", "HTTPS 模式下用于证书验证和跳转的 HTTP 地址（为空则不监听）")
	certDir := fs.String("cert-dir", "/var/lib/meshrelay/certs", "自动申请的证书缓存目录")
	certFile := fs.String("tls-cert", "", "自备 TLS 证书文件（不自动申请）")
	keyFile := fs.String("tls-key", "", "自备 TLS 私钥文件")
	fs.Parse(args)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("读取配置 %s 失败: %v（先运行 meshrelay join）", *cfgPath, err)
	}
	n := relaynode.New(cfg, version, log.Printf)
	// 首次心跳取回节点地址和票据公钥，之后才能提供服务
	if err := n.Start(context.Background()); err != nil {
		log.Fatal(err)
	}
	mux := n

	newServer := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			// 中继连接会被接管（Hijack），只能走 HTTP/1.1；禁用 HTTP/2
			TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		}
	}

	regionURL := n.Region().URL
	u, err := url.Parse(regionURL)
	if err != nil || u.Host == "" {
		log.Fatalf("节点地址无效: %q（在管理后台修改）", regionURL)
	}
	if u.Scheme != "https" {
		addr := *listen
		if addr == "" {
			addr = ":" + portOr(u, "80")
		}
		log.Printf("MeshNet 中继启动: HTTP %s（%s）——明文，仅用于测试或前面有 HTTPS 反向代理", addr, regionURL)
		log.Fatal(newServer(addr, mux).ListenAndServe())
	}
	addr := *listen
	if addr == "" {
		addr = ":" + portOr(u, "443")
	}
	hs := newServer(addr, mux)
	if *certFile != "" {
		log.Printf("MeshNet 中继启动: HTTPS %s（%s，自备证书）", addr, regionURL)
		if *httpAddr != "" {
			go serveHTTP(newServer(*httpAddr, redirectHandler(mux)))
		}
		log.Fatal(hs.ListenAndServeTLS(*certFile, *keyFile))
	}
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		// 节点地址可以在管理后台修改：按当前地址决定为哪个域名申请证书
		HostPolicy: func(_ context.Context, host string) error {
			if h := n.Host(); h != "" && strings.EqualFold(host, h) {
				return nil
			}
			return fmt.Errorf("域名 %q 不是本节点地址", host)
		},
		Cache: autocert.DirCache(*certDir),
	}
	if *httpAddr != "" {
		go serveHTTP(newServer(*httpAddr, m.HTTPHandler(redirectHandler(mux))))
	}
	tc := m.TLSConfig()
	tc.NextProtos = []string{"http/1.1", "acme-tls/1"}
	hs.TLSConfig = tc
	log.Printf("MeshNet 中继启动: %s（自动申请证书）", regionURL)
	log.Fatal(hs.ListenAndServeTLS("", ""))
}

func serveHTTP(hs *http.Server) {
	if err := hs.ListenAndServe(); err != nil {
		log.Printf("警告: HTTP %s 监听失败（证书仍可通过 443 端口验证）: %v", hs.Addr, err)
	}
}

// redirectHandler：HTTP 上只提供健康检查和延迟探测，其他请求跳转到 HTTPS。
func redirectHandler(mux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || r.URL.Path == protocol.RelayProbePath {
			mux.ServeHTTP(w, r)
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusFound)
	})
}

func portOr(u *url.URL, def string) string {
	if p := u.Port(); p != "" {
		return p
	}
	return def
}
