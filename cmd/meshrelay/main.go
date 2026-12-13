// meshrelay 是 MeshNet 的独立中继节点：只转发设备之间的 WireGuard 密文，不保存任何账号数据。
//
// 节点由控制服务器的管理后台管理：在后台添加节点后，复制加入命令到节点服务器上执行即可，
// 安装脚本会下载本程序、用一次性令牌加入并注册为 systemd 服务。之后端口、名称等在后台修改，
// 程序有新版本时自动升级。节点使用自签证书，客户端按控制服务器下发的公钥指纹校验。手动使用：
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
	"strconv"
	"strings"
	"time"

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
  meshrelay ports                                            显示需要放行的端口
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
	case "ports":
		cmdPorts(os.Args[2:])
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
	fmt.Printf("已加入 %s（节点 ID %d：%s %s），配置保存在 %s\n", cfg.Server, cfg.ID, cfg.Region.Name, cfg.Region.URL, *cfgPath)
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
	stateDir := fs.String("state-dir", "/var/lib/meshrelay", "保存 TLS 私钥的目录（私钥不变，证书指纹就不变）")
	listen := fs.String("listen", "", "监听地址，默认按节点地址中的端口（未写端口时 https 为 443）")
	certFile := fs.String("tls-cert", "", "自备证书文件（默认使用自签证书，自动续签）")
	keyFile := fs.String("tls-key", "", "自备证书的私钥文件")
	noUpdate := fs.Bool("no-auto-update", false, "不自动升级")
	fs.Parse(args)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("读取配置 %s 失败: %v（先运行 meshrelay join）", *cfgPath, err)
	}
	exe := ""
	if !*noUpdate && version != "dev" {
		if p, err := os.Executable(); err == nil {
			if p, err = filepath.EvalSymlinks(p); err == nil {
				exe = p
			}
		}
	}
	n := relaynode.New(cfg, relaynode.Options{
		Version:  version,
		StateDir: *stateDir,
		CertFile: *certFile,
		KeyFile:  *keyFile,
		Exe:      exe,
		Logf:     log.Printf,
		// 由 systemd 负责重新启动（Restart=always）
		Restart: func(reason string) {
			log.Printf("%s，退出后由系统服务重新启动", reason)
			time.Sleep(time.Second)
			os.Exit(0)
		},
		OnRegion: func(r protocol.RelayRegion) {
			cfg.Region = r
			if err := saveConfig(*cfgPath, cfg); err != nil {
				log.Printf("保存配置失败: %v", err)
			}
		},
	})
	// 首次心跳取回节点地址和票据公钥，之后才能提供服务
	if err := n.Start(context.Background()); err != nil {
		log.Fatal(err)
	}
	region := n.Region()
	u, err := url.Parse(region.URL)
	if err != nil || u.Host == "" {
		log.Fatalf("节点地址无效: %q（在管理后台修改）", region.URL)
	}
	port, err := relaynode.Ports(region)
	if err != nil {
		log.Fatal(err)
	}
	addr := *listen
	if addr == "" {
		addr = ":" + strconv.Itoa(port)
	}

	if region.STUNPort > 0 {
		pc, err := net.ListenPacket("udp", ":"+strconv.Itoa(region.STUNPort))
		if err != nil {
			log.Printf("警告: STUN 端口 UDP %d 监听失败: %v", region.STUNPort, err)
			n.SetSTUNError(err)
		} else {
			log.Printf("STUN 服务: UDP %d", region.STUNPort)
			go n.ServeSTUN(pc)
		}
		// 立即上报 STUN 状态，不必等下一次心跳
		go func() {
			time.Sleep(200 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			n.Heartbeat(ctx)
		}()
	}

	hs := &http.Server{
		Addr:              addr,
		Handler:           n,
		ReadHeaderTimeout: 10 * time.Second,
		// 中继连接会被接管（Hijack），只能走 HTTP/1.1；禁用 HTTP/2
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	if u.Scheme != "https" {
		log.Printf("MeshNet 中继启动: HTTP %s（%s）——明文，仅用于测试或前面有 HTTPS 反向代理", addr, region.URL)
		log.Fatal(hs.ListenAndServe())
	}
	hs.TLSConfig = n.TLSConfig()
	log.Printf("MeshNet 中继启动: %s（监听 %s）", region.URL, addr)
	log.Fatal(hs.ListenAndServeTLS("", ""))
}

// cmdPorts 输出节点需要放行的端口（安装脚本用）：第一行 TCP 端口，第二行 STUN 的 UDP 端口（0 表示没有）。
func cmdPorts(args []string) {
	fs := flag.NewFlagSet("ports", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfig, "配置文件路径")
	fs.Parse(args)
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	port, err := relaynode.Ports(cfg.Region)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(port)
	fmt.Println(cfg.Region.STUNPort)
}
