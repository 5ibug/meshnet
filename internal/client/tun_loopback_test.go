package client

import (
	"net/netip"
	"os"
	"testing"

	"golang.zx2c4.com/wireguard/tun"
)

// fakeTUN 按顺序返回预设的包，并记录写回的包。
type fakeTUN struct {
	reads   [][][]byte // 每次 Read 返回一批包
	written [][]byte
}

func (f *fakeTUN) File() *os.File           { return nil }
func (f *fakeTUN) MTU() (int, error)        { return 1280, nil }
func (f *fakeTUN) Name() (string, error)    { return "fake", nil }
func (f *fakeTUN) Events() <-chan tun.Event { return nil }
func (f *fakeTUN) Close() error             { return nil }
func (f *fakeTUN) BatchSize() int           { return 4 }

func (f *fakeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	batch := f.reads[0]
	f.reads = f.reads[1:]
	for i, p := range batch {
		sizes[i] = copy(bufs[i][offset:], p)
	}
	return len(batch), nil
}

func (f *fakeTUN) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		f.written = append(f.written, append([]byte(nil), b[offset:]...))
	}
	return len(bufs), nil
}

func ipv4Packet(dst netip.Addr, marker byte) []byte {
	p := make([]byte, 28)
	p[0] = 0x45
	d := dst.As4()
	copy(p[16:20], d[:])
	p[27] = marker
	return p
}

func TestLoopbackTUN(t *testing.T) {
	self := netip.MustParseAddr("10.88.0.1")
	peer := netip.MustParseAddr("10.88.0.2")
	f := &fakeTUN{reads: [][][]byte{
		{ipv4Packet(self, 1)}, // 整批都是发给自己的，应继续读下一批
		{ipv4Packet(peer, 2), ipv4Packet(self, 3), ipv4Packet(peer, 4)}, // 混合
	}}
	dev := wrapLoopback(f, self, nil)

	const offset = 16
	bufs := make([][]byte, 4)
	for i := range bufs {
		bufs[i] = make([]byte, offset+1500)
	}
	sizes := make([]int, 4)
	n, err := dev.Read(bufs, sizes, offset)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应返回 2 个发往对端的包，实际 %d", n)
	}
	for i, want := range []byte{2, 4} {
		if got := bufs[i][offset+sizes[i]-1]; got != want {
			t.Errorf("第 %d 个包标记 = %d，期望 %d", i, got, want)
		}
	}
	if len(f.written) != 2 || f.written[0][27] != 1 || f.written[1][27] != 3 {
		t.Fatalf("发给本机的包应被写回网卡: %v", f.written)
	}
}
