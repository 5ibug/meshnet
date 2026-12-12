package portmap

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

var loopback = func() (netip.Addr, error) { return netip.MustParseAddr("127.0.0.1"), nil }

// fakePMP 在本地端口上模拟网关：pcp 为 false 时只支持 NAT-PMP。
func fakePMP(t *testing.T, pcp bool) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	old := pmpPort
	pmpPort = uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	t.Cleanup(func() { pmpPort = old })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req := buf[:n]
			switch {
			case req[0] == 2 && pcp: // PCP MAP
				resp := make([]byte, 60)
				copy(resp, req)
				resp[1] = 0x81
				resp[3] = 0
				binary.BigEndian.PutUint32(resp[4:], 3600)
				copy(resp[24:36], req[24:36])
				binary.BigEndian.PutUint16(resp[42:], 41700)
				ext := netip.MustParseAddr("203.0.113.7").As16()
				ext[10], ext[11] = 0xff, 0xff
				copy(resp[44:60], ext[:])
				pc.WriteTo(resp, from)
			case req[0] == 2: // 不支持 PCP
				pc.WriteTo([]byte{0, 0x81, 0, 1}, from)
			case req[0] == 0 && req[1] == 0: // NAT-PMP 公网地址
				resp := make([]byte, 12)
				resp[1] = 128
				copy(resp[8:], []byte{198, 51, 100, 9})
				pc.WriteTo(resp, from)
			case req[0] == 0 && req[1] == 1: // NAT-PMP 映射
				resp := make([]byte, 16)
				resp[1] = 129
				copy(resp[8:10], req[4:6])
				binary.BigEndian.PutUint16(resp[10:], 41800)
				binary.BigEndian.PutUint32(resp[12:], 3600)
				pc.WriteTo(resp, from)
			}
		}
	}()
}

func TestPCP(t *testing.T) {
	fakePMP(t, true)
	c := &Client{Gateway: loopback, SSDPAddr: "127.0.0.1:9", Logf: t.Logf}
	m := c.Map(context.Background(), 41700)
	if m == nil || m.Protocol != "PCP" || m.External.String() != "203.0.113.7:41700" {
		t.Fatalf("PCP 映射异常: %v", m)
	}
	// 再次调用使用缓存
	if c.Map(context.Background(), 41700) != m {
		t.Fatal("有效期内应复用映射")
	}
}

func TestNATPMP(t *testing.T) {
	fakePMP(t, false)
	c := &Client{Gateway: loopback, SSDPAddr: "127.0.0.1:9", Logf: t.Logf}
	start := time.Now()
	m := c.Map(context.Background(), 41700)
	if m == nil || m.Protocol != "NAT-PMP" || m.External.String() != "198.51.100.9:41800" {
		t.Fatalf("NAT-PMP 映射异常: %v", m)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("网关不支持 PCP 时应立即改用 NAT-PMP，实际耗时 %v", d)
	}
}

func TestUPnP(t *testing.T) {
	var added []string
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/desc.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><root><device><deviceList><device><deviceList><device>
<serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl</controlURL></service></serviceList>
</device></deviceList></device></deviceList></device></root>`)
	})
	mux.HandleFunc("/ctl", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		action := r.Header.Get("SOAPAction")
		switch {
		case strings.Contains(action, "GetExternalIPAddress"):
			fmt.Fprint(w, `<s:Envelope><s:Body><u:GetExternalIPAddressResponse><NewExternalIPAddress>192.0.2.44</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`)
		case strings.Contains(action, "AddPortMapping"):
			// 第一个端口被占用（718），第二个成功
			if len(added) == 0 {
				added = append(added, "conflict")
				w.WriteHeader(500)
				fmt.Fprint(w, `<errorCode>718</errorCode>`)
				return
			}
			if !strings.Contains(string(body), "<NewInternalPort>41700</NewInternalPort>") {
				t.Errorf("内部端口不对: %s", body)
			}
			added = append(added, "ok")
			fmt.Fprint(w, `<ok/>`)
		case strings.Contains(action, "DeletePortMapping"):
			added = append(added, "deleted")
			fmt.Fprint(w, `<ok/>`)
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	base = ts.URL

	// 模拟 SSDP：收到 M-SEARCH 回复设备描述地址
	pc, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if strings.HasPrefix(string(buf[:n]), "M-SEARCH") {
				pc.WriteTo([]byte("HTTP/1.1 200 OK\r\nLOCATION: "+base+"/desc.xml\r\n\r\n"), from)
			}
		}
	}()
	c := &Client{
		Gateway:  func() (netip.Addr, error) { return netip.Addr{}, fmt.Errorf("无网关") },
		SSDPAddr: pc.LocalAddr().String(),
		Logf:     t.Logf,
	}
	m := c.Map(context.Background(), 41700)
	if m == nil || m.Protocol != "UPnP" || m.External.Addr().String() != "192.0.2.44" || m.External.Port() == 41700 {
		t.Fatalf("UPnP 映射异常: %v（%v）", m, added)
	}
	c.Close()
	if added[len(added)-1] != "deleted" {
		t.Fatalf("关闭时应删除映射: %v", added)
	}
}

func TestUsableExternal(t *testing.T) {
	for s, want := range map[string]bool{"8.8.8.8": true, "192.168.1.1": false, "100.64.3.4": false, "10.0.0.1": false} {
		if usableExternal(netip.MustParseAddr(s)) != want {
			t.Errorf("usableExternal(%s) 应为 %v", s, want)
		}
	}
}
