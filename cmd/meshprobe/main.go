// meshprobe 是部署诊断工具：在本机用用户态网络栈模拟两台设备，登录到指定服务器，
// 经中继互相收发数据并报告耗时，最后注销这两台测试设备。不需要管理员权限，不创建系统网卡。
//
//	meshprobe --server https://mesh.example.com --user probe --password xxxxxx
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/key"
	"github.com/5ibug/meshnet/internal/magicsock"
	"github.com/5ibug/meshnet/internal/protocol"
)

type node struct {
	name string
	opts client.Options
	done chan error

	mu  sync.Mutex
	net *netstack.Net
	nm  *protocol.NetMap
	ms  *magicsock.Conn
}

func newNode(dir, server, user, password, name string, verbose, p2p bool) *node {
	n := &node{name: name, done: make(chan error, 1)}
	n.opts = client.Options{
		StatePath: filepath.Join(dir, name+".json"),
		ServerURL: server,
		User:      user,
		Password:  password,
		Hostname:  name,
		MakeTUN: func(self netip.Addr, _ netip.Prefix, mtu int) (tun.Device, error) {
			tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{self}, nil, mtu)
			n.mu.Lock()
			n.net = tnet
			n.mu.Unlock()
			return tdev, err
		},
		OnNetMap: func(nm *protocol.NetMap) {
			n.mu.Lock()
			n.nm = nm
			n.mu.Unlock()
		},
		Logf: func(f string, a ...any) {
			if verbose {
				log.Printf("["+name+"] "+f, a...)
			}
		},
		// 两台模拟设备在同一台机器上，开启 P2P 会直接走本机网络；默认关闭以测试中继
		DisableDirect: !p2p,
		OnConn: func(c *magicsock.Conn) {
			n.mu.Lock()
			n.ms = c
			n.mu.Unlock()
		},
	}
	return n
}

func (n *node) waitPeerOnline(peer string, timeout time.Duration) (netip.Addr, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-n.done:
			return netip.Addr{}, fmt.Errorf("%s 已退出: %w", n.name, err)
		default:
		}
		n.mu.Lock()
		nm := n.nm
		n.mu.Unlock()
		if nm != nil {
			for _, p := range nm.Peers {
				if p.Name == peer && p.Online {
					return p.IP, nil
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return netip.Addr{}, fmt.Errorf("%s 等待 %s 上线超时（中继连接可能没有建立）", n.name, peer)
}

func main() {
	server := flag.String("server", "", "服务器地址")
	user := flag.String("user", "", "测试账号")
	password := flag.String("password", "", "测试账号密码（至少 6 位）")
	size := flag.Int("size", 1<<20, "测试传输的数据量（字节）")
	verbose := flag.Bool("v", false, "输出客户端日志")
	hold := flag.Duration("hold", 0, "测试完成后保持模拟设备在线的时长（用于演示或观察管理后台）")
	p2p := flag.Bool("p2p", false, "开启 P2P 直连（默认只测中继；开启后同机的两台模拟设备会直连）")
	flag.Parse()
	if *server == "" || *user == "" || *password == "" {
		flag.Usage()
		os.Exit(2)
	}
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if err := run(*server, *user, *password, *size, *verbose, *p2p, *hold); err != nil {
		log.Printf("❌ %v", err)
		os.Exit(1)
	}
	log.Printf("✅ 全部通过")
}

func step(name string) func() {
	start := time.Now()
	log.Printf("▶ %s", name)
	return func() { log.Printf("  完成，用时 %v", time.Since(start).Round(time.Millisecond)) }
}

func run(server, user, password string, size int, verbose, p2p bool, hold time.Duration) error {
	dir, err := os.MkdirTemp("", "meshprobe")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	a := newNode(dir, server, user, password, "probe-a", verbose, p2p)
	b := newNode(dir, server, user, password, "probe-b", verbose, p2p)
	defer func() {
		cancel()
		for _, n := range []*node{a, b} {
			select {
			case <-n.done:
			case <-time.After(5 * time.Second):
			}
			st, err := client.LoadState(n.opts.StatePath)
			if err == nil && st.Token != "" {
				lctx, lcancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := client.Logout(lctx, st.Server, st.Token); err != nil {
					log.Printf("注销 %s 失败: %v", n.name, err)
				}
				lcancel()
			}
		}
		log.Printf("测试设备已注销")
	}()

	done := step("两台模拟设备登录并连接中继")
	for _, n := range []*node{a, b} {
		go func() { n.done <- client.Run(ctx, n.opts) }()
	}
	ipB, err := a.waitPeerOnline("probe-b", 30*time.Second)
	if err != nil {
		return err
	}
	if _, err := b.waitPeerOnline("probe-a", 30*time.Second); err != nil {
		return err
	}
	done()
	a.mu.Lock()
	log.Printf("  probe-a=%v probe-b=%v", a.nm.Self.IP, ipB)
	a.mu.Unlock()

	b.mu.Lock()
	bnet := b.net
	b.mu.Unlock()
	ln, err := bnet.ListenTCPAddrPort(netip.AddrPortFrom(ipB, 7000))
	if err != nil {
		return err
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()

	a.mu.Lock()
	anet := a.net
	a.mu.Unlock()

	done = step("建立 TCP 连接（含 WireGuard 握手）")
	dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
	defer dcancel()
	c, err := anet.DialContextTCPAddrPort(dctx, netip.AddrPortFrom(ipB, 7000))
	if err != nil {
		return fmt.Errorf("建立连接失败: %w", err)
	}
	defer c.Close()
	done()

	small := []byte("ping")
	if p2p {
		done = step("等待 P2P 打洞（最长 10 秒，期间持续发包）")
		a.mu.Lock()
		ms, nm := a.ms, a.nm
		a.mu.Unlock()
		var bKey key.Public
		for _, p := range nm.Peers {
			if p.Name == "probe-b" {
				bKey = p.NodeKey
			}
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, _, ok := ms.Path(bKey); ok {
				break
			}
			c.SetDeadline(time.Now().Add(10 * time.Second))
			c.Write(small)
			io.ReadFull(c, make([]byte, len(small)))
			time.Sleep(100 * time.Millisecond)
		}
		done()
	}
	start := time.Now()
	for i := 0; i < 5; i++ {
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write(small); err != nil {
			return err
		}
		buf := make([]byte, len(small))
		if _, err := io.ReadFull(c, buf); err != nil {
			return fmt.Errorf("往返失败: %w", err)
		}
	}
	log.Printf("▶ 小包往返延迟（5 次平均）: %v", (time.Since(start) / 5).Round(time.Millisecond))

	done = step(fmt.Sprintf("回显 %d KB 数据", size>>10))
	payload := make([]byte, size)
	rand.Read(payload)
	c.SetDeadline(time.Now().Add(120 * time.Second))
	start = time.Now()
	werr := make(chan error, 1)
	go func() { _, err := c.Write(payload); werr <- err }()
	got := make([]byte, size)
	if _, err := io.ReadFull(c, got); err != nil {
		return fmt.Errorf("读取回显失败: %w", err)
	}
	if err := <-werr; err != nil {
		return err
	}
	if !bytes.Equal(got, payload) {
		return errors.New("回显数据不一致")
	}
	el := time.Since(start)
	done()
	log.Printf("  吞吐（双向各 %d KB）: %.2f MB/s", size>>10, float64(size)/el.Seconds()/1e6)
	a.mu.Lock()
	ms, nm := a.ms, a.nm
	a.mu.Unlock()
	for _, p := range nm.Peers {
		if p.Name == "probe-b" {
			if addr, lat, ok := ms.Path(p.NodeKey); ok {
				log.Printf("▶ 连接方式: P2P 直连 %v（延迟 %v）", addr, lat.Round(100*time.Microsecond))
			} else {
				log.Printf("▶ 连接方式: 中继")
			}
		}
	}
	if hold > 0 {
		log.Printf("▶ 保持在线 %v", hold)
		time.Sleep(hold)
	}
	return nil
}
