package mesh

import (
	"errors"
	"os"
	"sync"

	"golang.zx2c4.com/wireguard/tun"
)

// tunHolder 持有系统 VPN 的 TUN 网卡。
//
// client.Backend 每次断线重连都会重新调用 MakeTUN，并在连接结束时 Close 网卡；
// 而系统 VPN 应该在整个连接期间保持（关掉 fd 等于断开 VPN）。所以这里持有真实网卡，
// 每次连接拿到一个"视图"：视图的 Close 只让该视图的 Read 返回错误（让旧的 wireguard 设备退出），
// 不关闭底层网卡。
//
// iOS 的 utun 只能由系统在 setTunnelNetworkSettings 时建立，路由变化时继续用同一个 utun；
// Android 改不了已建立的 VPN 接口，路由变化时宿主重新 establish 得到新的 fd。
// attach 可以随时换 fd：读到的包都进同一个队列，视图写入时用当前的网卡，
// 正在使用的 wireguard 设备不受影响。
type tunHolder struct {
	logf func(string, ...any)

	mu      sync.RWMutex
	dev     tun.Device  // 当前的真实网卡
	packets chan []byte // 当前网卡读到的包；网卡关闭后重新创建
	cur     *tunView
}

var (
	errViewClosed = errors.New("虚拟网卡视图已关闭")
	errNoTUN      = errors.New("虚拟网卡未打开")
)

// readBufSize 大于 MTU 1280 加上 wireguard-go 预留的头部偏移。
const readBufSize = 2048

// attach 用宿主交来的 fd 创建网卡，替换（并关闭）之前的网卡。
// 宿主交回的仍是当前网卡的 fd 时（iOS 系统 VPN 设置变化后仍是同一个 utun）继续沿用。
func (h *tunHolder) attach(fd int) error {
	h.mu.RLock()
	cur := h.dev
	h.mu.RUnlock()
	if cur != nil {
		if f := cur.File(); f != nil && int(f.Fd()) == fd {
			return nil
		}
	}
	dev, err := createTUN(fd)
	if err != nil {
		// 不在这里关闭 fd：出错时 wireguard-go 可能已经用它创建了 os.File，再关一次会误关别的 fd
		return err
	}
	h.mu.Lock()
	old := h.dev
	h.dev = dev
	if h.packets == nil {
		h.packets = make(chan []byte, 256)
	}
	out := h.packets
	h.mu.Unlock()
	go h.readLoop(dev, out)
	if old != nil {
		old.Close() // 旧网卡的 readLoop 发现自己已被替换，安静退出
	}
	return nil
}

func (h *tunHolder) opened() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.dev != nil
}

func (h *tunHolder) current() tun.Device {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.dev
}

// readLoop 是唯一读取 dev 的 goroutine，读到的包交给当前视图。
func (h *tunHolder) readLoop(dev tun.Device, out chan []byte) {
	bufs := [][]byte{make([]byte, readBufSize)}
	sizes := []int{0}
	const offset = 16 // wireguard-go 写入时会在包前预留头部空间；读取用的偏移由视图处理
	for {
		n, err := dev.Read(bufs, sizes, offset)
		if err != nil {
			h.mu.Lock()
			if h.dev == dev {
				// 当前网卡意外出错：关闭队列让 wireguard 设备退出，下次连接时重新 OpenTUN
				h.logf("虚拟网卡读取结束: %v", err)
				h.dev = nil
				h.packets = nil
				close(out)
				dev.Close()
			}
			h.mu.Unlock()
			return
		}
		for i := 0; i < n; i++ {
			p := make([]byte, sizes[i])
			copy(p, bufs[i][offset:offset+sizes[i]])
			select {
			case out <- p:
			default: // 队列满时丢包，由上层协议重传
			}
		}
	}
}

// view 返回一个新的视图，并关闭之前的视图。调用前必须已经 attach。
func (h *tunHolder) view() tun.Device {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur != nil {
		h.cur.Close()
	}
	v := &tunView{h: h, packets: h.packets, closed: make(chan struct{}), events: make(chan tun.Event, 1)}
	v.events <- tun.EventUp
	h.cur = v
	return v
}

// close 关闭视图和网卡（系统 VPN 随之断开）。
func (h *tunHolder) close() {
	h.mu.Lock()
	cur, dev := h.cur, h.dev
	h.cur, h.dev, h.packets = nil, nil, nil
	h.mu.Unlock()
	if cur != nil {
		cur.Close()
	}
	if dev != nil {
		dev.Close() // readLoop 发现 h.dev 已不是它，安静退出
	}
}

type tunView struct {
	h       *tunHolder
	packets chan []byte
	closed  chan struct{}
	once    sync.Once
	events  chan tun.Event
}

func (v *tunView) File() *os.File {
	if d := v.h.current(); d != nil {
		return d.File()
	}
	return nil
}

func (v *tunView) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-v.closed:
		return 0, errViewClosed
	case p, ok := <-v.packets:
		if !ok {
			return 0, os.ErrClosed
		}
		sizes[0] = copy(bufs[0][offset:], p)
		return 1, nil
	}
}

func (v *tunView) Write(bufs [][]byte, offset int) (int, error) {
	select {
	case <-v.closed:
		return 0, errViewClosed
	default:
	}
	d := v.h.current()
	if d == nil {
		return 0, errNoTUN
	}
	return d.Write(bufs, offset)
}

func (v *tunView) MTU() (int, error) {
	if d := v.h.current(); d != nil {
		return d.MTU()
	}
	return 0, errNoTUN
}

func (v *tunView) Name() (string, error) {
	if d := v.h.current(); d != nil {
		return d.Name()
	}
	return "", errNoTUN
}

func (v *tunView) Events() <-chan tun.Event { return v.events }
func (v *tunView) BatchSize() int           { return 1 }

func (v *tunView) Close() error {
	v.once.Do(func() {
		close(v.closed)
		close(v.events)
	})
	return nil
}
