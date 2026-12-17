// Package mesh 是 MeshNet 手机客户端（iOS、Android）的 Go 核心门面，供 gomobile bind 使用：
//
//	iOS:     gomobile bind -target=ios,iossimulator ./mobile    → Mesh.xcframework（Swift 前缀 Mesh）
//	Android: gomobile bind -target=android -javapkg net.ibug.meshnet.core ./mobile → mesh.aar
//
// 两个平台共用引擎的生命周期、状态、登录注销和虚拟网卡的持有逻辑；只有宿主接口有差别，
// 用 build tag 区分（host_ios.go / host_other.go）：
//
//   - Host.UpdateRoutes：iOS 在原来的 utun 上改 includedRoutes；Android 改不了已建立的 VPN 接口，
//     要重新 establish 并返回新的 fd。
//   - Engine.Stop：iOS 带 userInitiated 参数（对应 NEPacketTunnelProvider.stopTunnel 的原因）。
//   - Engine.SetNetwork：只有 Android 有。Android 11 起应用读不到网卡地址，由宿主报告本机地址和上游 DNS。
//
// 只使用 gomobile 支持的类型；复杂数据一律传 JSON 字符串。
// 改动导出的类型和方法会影响 meshnet-ios 和 meshnet-android 的调用代码，CI 会对两个平台各编译一次。
package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"github.com/5ibug/meshnet/internal/client"
	"github.com/5ibug/meshnet/internal/protocol"
)

// Config 是创建引擎的参数。
type Config struct {
	StatePath string // state.json 路径（iOS：App Group 里；Android：context.filesDir/state.json）
	Hostname  string // 设备名
	Version   string // 客户端版本（与主版本一致）
	MTU       int    // 0 表示默认 1280
	LowMemory bool   // iOS 扩展：限制 Go 运行时与 wireguard-go 的内存（扩展约 50MB 上限）
	Verbose   bool
}

// Engine 包装 client.Backend。整个应用（iOS：整个扩展）只创建一个。
type Engine struct {
	cfg  Config
	host Host
	b    *client.Backend
	tun  *tunHolder

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	routes  []netip.Prefix
	lastCfg tunConfig

	platform // 平台相关的状态（Android：宿主报告的网络信息）
}

// tunConfig 是交给宿主建立系统 VPN 的配置（OpenTUN 的 cfgJSON）。
type tunConfig struct {
	IP        string   `json:"ip"`
	Prefix    string   `json:"prefix"`
	MTU       int      `json:"mtu"`
	DNS       string   `json:"dns"`
	DNSSuffix string   `json:"dns_suffix"`
	Routes    []string `json:"routes"`
}

var tuneOnce sync.Once

// NewEngine 创建引擎（不连接）。
func NewEngine(cfg *Config, host Host) (e *Engine, err error) {
	defer recoverErr(&err)
	if cfg == nil || cfg.StatePath == "" {
		return nil, errors.New("缺少 StatePath")
	}
	if host == nil {
		return nil, errors.New("缺少 Host")
	}
	if cfg.LowMemory {
		tuneOnce.Do(tuneForExtension)
	}
	e = &Engine{cfg: *cfg, host: host}
	e.tun = &tunHolder{logf: e.logf}
	o := client.Options{
		StatePath: cfg.StatePath,
		Hostname:  cfg.Hostname,
		Version:   cfg.Version,
		MTU:       cfg.MTU,
		Verbose:   cfg.Verbose,
		// 指定监听端口时不做端口映射（手机上拿不到默认网关，iOS 沙盒也不能执行 route 命令）
		ListenAddr: ":41700",
		MakeTUN:    e.makeTUN,
		OnNetMap:   e.onNetMap,
		Logf:       e.logf,
	}
	e.platformOptions(&o)
	e.b = client.NewBackend(o)
	return e, nil
}

// Login 发起浏览器授权登录，返回 {"url":"…","code":"…"}：界面打开 url 并显示 code。
// 用户在网页上批准后 Go 自动保存 state.json，Status() 的 state 从 logging_in 变为已登录。
// server 为空时用已保存的服务器（没有则用默认服务器）。不需要先 Start。
func (e *Engine) Login(server string) (_ string, err error) {
	defer recoverErr(&err)
	ap, err := e.b.Login(server)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(ap)
	return string(b), nil
}

// Start 在后台运行连接循环（断线自动重连），立即返回。由系统 VPN 启动时调用。
func (e *Engine) Start() (err error) {
	defer recoverErr(&err)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return nil
	}
	// 手机上的连接开关由系统 VPN 决定：启动时清除"已断开"标记
	st, err := client.LoadState(e.cfg.StatePath)
	if err != nil {
		return err
	}
	if st.Token == "" {
		return errors.New("尚未登录")
	}
	if st.Disconnected {
		st.Disconnected = false
		if err := st.Save(e.cfg.StatePath); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				e.logf("引擎异常退出: %v\n%s", r, debug.Stack())
			}
		}()
		if err := e.b.Run(ctx); err != nil {
			e.logf("引擎退出: %v", err)
		}
	}(e.done)
	return nil
}

// stop 停止连接并等待退出（最多 10 秒），关闭虚拟网卡（系统 VPN 随之断开）。
// 导出的 Stop 按平台定义（见 host_ios.go / host_other.go）。
func (e *Engine) stop() {
	defer recoverLog(e)
	e.mu.Lock()
	cancel, done := e.cancel, e.done
	e.cancel, e.done = nil, nil
	e.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		e.logf("等待引擎退出超时")
	}
	e.tun.close()
	e.mu.Lock()
	e.lastCfg = tunConfig{} // 下次 Start 重新建立系统 VPN
	e.mu.Unlock()
}

// Running 报告连接循环是否在运行（VPN 是否打开）。
func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancel != nil
}

// Status 返回 client.Status 的 JSON。
// state：needs_login、logging_in（带 auth_url、auth_code）、stopped（VPN 未打开）、starting、running。
func (e *Engine) Status() (s string) {
	defer recoverLog(e)
	st := e.b.Status()
	// 核心按 state.json 判断；在手机上 VPN 没打开就是已断开
	if !e.Running() && (st.State == "starting" || st.State == "running") {
		st.State = "stopped"
	}
	b, _ := json.Marshal(st)
	return string(b)
}

// Logout 注销本设备（断开、通知服务器并清除令牌）。
func (e *Engine) Logout() (err error) {
	defer recoverErr(&err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return e.b.Logout(ctx)
}

// NetworkChanged 由宿主在底层网络切换（或其地址变化）时调用，核心立即重建连接
// （重置 P2P 路径、重连中继、重新收集候选地址）；未连接时让等待中的重连马上重试。
// 核心会合并 300 ms 内的多次调用，但每次（合并后）都会无条件重建，连接会短暂抖动，
// 所以只在真的换了网络时调用：Android 在 ConnectivityManager 报告切换到另一个网络时，
// iOS 在物理网卡或网关变化时（NWPathMonitor 在网络没变时也会频繁回调，要先过滤）。
// 核心不按本机地址判断“没变就跳过”：换到另一个分配了相同内网地址的 Wi-Fi 时地址不变，但必须重建。
// Android 调用前先用 SetNetwork 更新网络信息。
func (e *Engine) NetworkChanged() {
	defer recoverLog(e)
	e.b.NetworkChanged()
}

// Sleep / Wake 对应 iOS NEPacketTunnelProvider 的 sleep / wake，目前不做处理：
// 唤醒后核心每 5 秒的网卡检测和保活会自行恢复连接。
func (e *Engine) Sleep() {}
func (e *Engine) Wake()  {}

// TrimMemory 把空闲内存还给系统（收到内存压力通知、onTrimMemory 时调用）。
func (e *Engine) TrimMemory() { debug.FreeOSMemory() }

// Version 返回 Go 运行时版本，用于日志。
func Version() string { return runtime.Version() }

func (e *Engine) logf(format string, args ...any) {
	e.host.Log(fmt.Sprintf(format, args...))
}

// tunCfgLocked 生成当前的系统 VPN 配置。调用者持有 e.mu。
func (e *Engine) tunCfgLocked(self netip.Addr, prefix netip.Prefix, mtu int) tunConfig {
	cfg := tunConfig{
		IP: self.String(), Prefix: prefix.String(), MTU: mtu,
		DNS: protocol.MagicDNSIP(prefix).String(), DNSSuffix: protocol.MagicDNSSuffix,
		Routes: []string{},
	}
	for _, r := range e.routes {
		cfg.Routes = append(cfg.Routes, r.String())
	}
	return cfg
}

// makeTUN 是 client.Options.MakeTUN：第一次由宿主建立系统 VPN，之后断线重连复用同一个网卡。
func (e *Engine) makeTUN(self netip.Addr, prefix netip.Prefix, mtu int) (tun.Device, error) {
	e.mu.Lock()
	cfg := e.tunCfgLocked(self, prefix, mtu)
	same := e.tun.opened() && e.lastCfg.IP == cfg.IP && e.lastCfg.Prefix == cfg.Prefix && e.lastCfg.MTU == cfg.MTU
	e.mu.Unlock()
	if same {
		return e.tun.view(), nil
	}
	b, _ := json.Marshal(cfg)
	fd, err := e.host.OpenTUN(string(b))
	if err != nil {
		return nil, err
	}
	if err := e.tun.attach(int(fd)); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.lastCfg = cfg
	e.mu.Unlock()
	go e.host.OnStatus(e.Status())
	return e.tun.view(), nil
}

// peerRoutes 收集对端的子网路由（排序去重）。不接受其他设备转发的网段时返回空。
func peerRoutes(nm *protocol.NetMap, accept bool) []netip.Prefix {
	var routes []netip.Prefix
	if accept {
		for _, p := range nm.Peers {
			routes = append(routes, p.Routes...)
		}
	}
	slices.SortFunc(routes, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	return slices.Compact(routes)
}

// onNetMap 在对端的子网路由变化时让宿主更新系统路由（平台差异见 updateSystemRoutes）。
func (e *Engine) onNetMap(nm *protocol.NetMap) {
	st, _ := client.LoadState(e.cfg.StatePath)
	routes := peerRoutes(nm, st == nil || !st.NoAcceptRoutes)
	e.mu.Lock()
	changed := !slices.Equal(routes, e.routes)
	e.routes = routes
	last := e.lastCfg
	e.mu.Unlock()
	if !changed || !e.tun.opened() || last.IP == "" {
		return // 还没有网卡时，路由在 OpenTUN 时一并设置
	}
	self, err1 := netip.ParseAddr(last.IP)
	prefix, err2 := netip.ParsePrefix(last.Prefix)
	if err1 != nil || err2 != nil {
		return
	}
	go func() {
		e.mu.Lock()
		cfg := e.tunCfgLocked(self, prefix, last.MTU)
		e.mu.Unlock()
		if err := e.updateSystemRoutes(cfg); err != nil {
			e.logf("更新子网路由失败: %v", err)
			return
		}
		e.logf("子网路由已更新：%v", cfg.Routes)
	}()
}

func recoverErr(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("内部错误: %v", r)
	}
}

func recoverLog(e *Engine) {
	if r := recover(); r != nil {
		e.logf("内部错误: %v\n%s", r, debug.Stack())
	}
}
