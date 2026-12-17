// meshcontrol 是 MeshNet 的服务端：控制面 + 中继，部署在一台有公网 IP 的服务器上。
//
// 正式部署（自动申请 Let's Encrypt 证书，需要域名已解析到本机，且 80/443 端口可访问）：
//
//	meshcontrol -domain mesh.example.com -data /var/lib/meshcontrol/data.db
//
// 本地 / 局域网测试（HTTP，明文）：
//
//	meshcontrol -listen :8080
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/5ibug/meshnet/internal/control"
)

// version 由 build.sh 通过 -ldflags "-X main.version=..." 写入；中继节点据此自动升级。
var version = "dev"

func main() {
	listen := flag.String("listen", ":8080", "HTTP 监听地址（未设置 -domain 时使用）")
	domain := flag.String("domain", "", "服务器域名；设置后在 443 端口启用 HTTPS 并自动申请证书")
	certDir := flag.String("cert-dir", "/var/lib/meshcontrol/certs", "自动申请的证书缓存目录")
	email := flag.String("acme-email", "", "证书到期提醒邮箱（可选）")
	data := flag.String("data", "meshcontrol.db", "SQLite 数据库路径（账号、设备、版本）；旧版的 .json 数据文件会在首次启动时自动导入")
	prefix := flag.String("prefix", "10.88.0.0/16", "虚拟网段")
	signup := flag.Bool("signup", true, "是否允许在网页 /user/ 上注册账号的初始值（之后以管理后台中的设置为准）")
	admins := flag.String("admin", "", "首次部署时的管理员账号，多个用逗号分隔：只在还没有任何管理员时生效（这个名字在网页上注册即成为管理员）")
	ipHeader := flag.String("client-ip-header", "", "CDN 回源时携带真实客户端地址的请求头，如阿里云 ESA 的 Ali-Real-Client-Ip（用于登录限速；为空时取 X-Forwarded-For 最后一项）")
	maxDevices := flag.Int("max-devices", 0, "每个账号最多登记的设备数（0 为默认 100，负数不限）")
	publicRoutes := flag.Bool("allow-public-routes", false, "允许子网路由转发公网网段（默认只允许 10/8、172.16/12、192.168/16、100.64/10）")
	publicURL := flag.String("public-url", "", "用户访问本服务的地址，如 https://mesh.example.com（经 CDN 回源时设置；-domain 模式自动推断）")
	cert := flag.String("tls-cert", "", "自备 TLS 证书文件（与 -domain 二选一）")
	keyFile := flag.String("tls-key", "", "自备 TLS 私钥文件")
	releaseDir := flag.String("release-dir", "", "管理后台上传的安装包保存目录（默认为数据文件所在目录下的 releases/）")
	showVersion := flag.Bool("version", false, "显示版本号")
	relayBinDir := flag.String("relay-bin-dir", "/usr/local/share/meshnet", "供独立中继节点下载的 meshrelay-linux-{amd64,arm64} 所在目录")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	p, err := netip.ParsePrefix(*prefix)
	if err != nil {
		log.Fatalf("网段格式错误: %v", err)
	}
	var adminList []string
	for _, a := range strings.Split(*admins, ",") {
		if a = strings.TrimSpace(a); a != "" {
			adminList = append(adminList, a)
		}
	}
	srv, err := control.New(control.Options{DataPath: *data, Prefix: p, AllowSignup: *signup, Admins: adminList, ClientIPHeader: *ipHeader, MaxDevicesPerUser: *maxDevices, AllowPublicRoutes: *publicRoutes, PublicURL: *publicURL, ReleaseDir: *releaseDir, RelayBinDir: *relayBinDir, Version: version})
	if err != nil {
		log.Fatal(err)
	}
	// 退出时关闭数据库：把 WAL 中的内容合并回 data.db，单独备份这一个文件也是完整的
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		if err := srv.Close(); err != nil {
			log.Printf("关闭数据库失败: %v", err)
		}
		os.Exit(0)
	}()
	newServer := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			// 中继连接会被接管（Hijack），只能走 HTTP/1.1；禁用 HTTP/2
			TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		}
	}

	switch {
	case *domain != "":
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(*domain),
			Cache:      autocert.DirCache(*certDir),
			Email:      *email,
		}
		// 80 端口：响应证书验证请求，其他请求重定向到 HTTPS
		go func() {
			hs := newServer(":80", m.HTTPHandler(nil))
			log.Printf("HTTP :80 用于证书验证与跳转")
			if err := hs.ListenAndServe(); err != nil {
				log.Printf("警告: 80 端口监听失败（证书仍可通过 443 端口验证）: %v", err)
			}
		}()
		hs := newServer(":443", srv)
		tc := m.TLSConfig()
		tc.NextProtos = []string{"http/1.1", "acme-tls/1"}
		hs.TLSConfig = tc
		log.Printf("MeshNet 控制面启动: https://%s（网段 %v，网页注册初始值=%v）", *domain, p, *signup)
		log.Fatal(hs.ListenAndServeTLS("", ""))
	case *cert != "":
		hs := newServer(*listen, srv)
		log.Printf("MeshNet 控制面启动: HTTPS %s（网段 %v，网页注册初始值=%v）", *listen, p, *signup)
		log.Fatal(hs.ListenAndServeTLS(*cert, *keyFile))
	default:
		hs := newServer(*listen, srv)
		log.Printf("MeshNet 控制面启动: HTTP %s（网段 %v，网页注册初始值=%v）——明文传输，仅用于测试", *listen, p, *signup)
		log.Fatal(hs.ListenAndServe())
	}
}
