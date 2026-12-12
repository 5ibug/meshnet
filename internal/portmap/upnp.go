package portmap

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// UPnP IGD：SSDP 组播发现路由器 → 读取设备描述 → 找到 WANIPConnection / WANPPPConnection 服务 →
// SOAP 调用 GetExternalIPAddress 与 AddPortMapping。

const ssdpDefault = "239.255.255.250:1900"

var ssdpTargets = []string{
	"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
	"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
}

var wanServices = []string{
	"urn:schemas-upnp-org:service:WANIPConnection:2",
	"urn:schemas-upnp-org:service:WANIPConnection:1",
	"urn:schemas-upnp-org:service:WANPPPConnection:1",
}

// 只信任局域网内的设备描述地址，避免被诱导访问外部地址。
func privateHost(u *url.URL) bool {
	a, err := netip.ParseAddr(u.Hostname())
	return err == nil && (a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast())
}

// discover 发送 SSDP M-SEARCH，返回各设备描述文件的地址。
func (c *Client) discover(ctx context.Context) ([]string, error) {
	target := c.SSDPAddr
	if target == "" {
		target = ssdpDefault
	}
	raddr, err := net.ResolveUDPAddr("udp4", target)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	for _, st := range ssdpTargets {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: " + st + "\r\n\r\n"
		conn.WriteToUDP([]byte(msg), raddr)
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetReadDeadline(deadline)
	var locs []string
	buf := make([]byte, 2048)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		for _, line := range strings.Split(string(buf[:n]), "\r\n") {
			k, v, ok := strings.Cut(line, ":")
			if ok && strings.EqualFold(strings.TrimSpace(k), "location") {
				loc := strings.TrimSpace(v)
				if u, err := url.Parse(loc); err == nil && privateHost(u) && !contains(locs, loc) {
					locs = append(locs, loc)
				}
			}
		}
	}
	if len(locs) == 0 {
		return nil, errors.New("没有发现 UPnP 网关")
	}
	return locs, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

type upnpDevice struct {
	Services []struct {
		Type       string `xml:"serviceType"`
		ControlURL string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []upnpDevice `xml:"deviceList>device"`
}

func (d *upnpDevice) find(types []string) (typ, ctrl string) {
	for _, t := range types {
		for _, s := range d.Services {
			if s.Type == t {
				return s.Type, s.ControlURL
			}
		}
	}
	for i := range d.Devices {
		if typ, ctrl = d.Devices[i].find(types); typ != "" {
			return
		}
	}
	return "", ""
}

var httpClient = &http.Client{Timeout: 3 * time.Second}

// wanService 读取设备描述，返回 WAN 连接服务的类型与控制地址。
func wanService(ctx context.Context, loc string) (typ, ctrl string, err error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", loc, nil)
	res, err := httpClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	var root struct {
		URLBase string     `xml:"URLBase"`
		Device  upnpDevice `xml:"device"`
	}
	if err := xml.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&root); err != nil {
		return "", "", err
	}
	typ, rel := root.Device.find(wanServices)
	if typ == "" {
		return "", "", errors.New("网关没有 WAN 连接服务")
	}
	base, _ := url.Parse(loc)
	if root.URLBase != "" {
		if b, err := url.Parse(root.URLBase); err == nil {
			base = b
		}
	}
	r, err := url.Parse(rel)
	if err != nil {
		return "", "", err
	}
	u := base.ResolveReference(r)
	if !privateHost(u) {
		return "", "", errors.New("控制地址不在局域网内")
	}
	return typ, u.String(), nil
}

// soap 调用 UPnP 动作，返回响应正文。
func soap(ctx context.Context, ctrl, typ, action string, args [][2]string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u="%s">`, action, typ)
	for _, a := range args {
		fmt.Fprintf(&b, "<%s>", a[0])
		xml.EscapeText(&b, []byte(a[1]))
		fmt.Fprintf(&b, "</%s>", a[0])
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	req, _ := http.NewRequestWithContext(ctx, "POST", ctrl, &b)
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#%s"`, typ, action))
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		code := between(string(body), "<errorCode>", "</errorCode>")
		return nil, fmt.Errorf("UPnP %s 失败: HTTP %d 错误码 %s", action, res.StatusCode, code)
	}
	return body, nil
}

func between(s, a, b string) string {
	_, rest, ok := strings.Cut(s, a)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, b)
	return strings.TrimSpace(v)
}

func (c *Client) upnp(ctx context.Context, port uint16) (*Mapping, error) {
	locs, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, loc := range locs {
		typ, ctrl, err := wanService(ctx, loc)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := soap(ctx, ctrl, typ, "GetExternalIPAddress", nil)
		if err != nil {
			lastErr = err
			continue
		}
		ext, err := netip.ParseAddr(between(string(body), "<NewExternalIPAddress>", "</NewExternalIPAddress>"))
		if err != nil || !usableExternal(ext) {
			lastErr = fmt.Errorf("UPnP 公网地址 %v 不是公网地址", ext)
			continue
		}
		u, _ := url.Parse(ctrl)
		ga, _ := netip.ParseAddr(u.Hostname())
		local := localAddrFor(ga)
		if !local.IsValid() {
			lastErr = errors.New("无法确定本机地址")
			continue
		}
		add := func(extPort uint16, lease int) error {
			_, err := soap(ctx, ctrl, typ, "AddPortMapping", [][2]string{
				{"NewRemoteHost", ""},
				{"NewExternalPort", fmt.Sprint(extPort)},
				{"NewProtocol", "UDP"},
				{"NewInternalPort", fmt.Sprint(port)},
				{"NewInternalClient", local.String()},
				{"NewEnabled", "1"},
				{"NewPortMappingDescription", "MeshNet"},
				{"NewLeaseDuration", fmt.Sprint(lease)},
			})
			return err
		}
		lease := leaseSeconds
		// 先申请与本地相同的外部端口；被同一局域网的其他设备占用（718）时换一个随机端口
		candidates := []uint16{port, uint16(20000 + time.Now().UnixNano()%40000)}
		extPort, ok := uint16(0), false
		for _, ep := range candidates {
			err = add(ep, lease)
			if err != nil && strings.Contains(err.Error(), "725") { // 部分路由器只支持永久映射
				err = add(ep, 0)
			}
			if err == nil {
				extPort, ok = ep, true
				break
			}
			lastErr = err
		}
		if !ok {
			continue
		}
		return &Mapping{
			Protocol: "UPnP",
			External: netip.AddrPortFrom(ext, extPort),
			Expires:  time.Now().Add(time.Duration(lease) * time.Second),
			release: func(ctx context.Context) error {
				_, err := soap(ctx, ctrl, typ, "DeletePortMapping", [][2]string{
					{"NewRemoteHost", ""}, {"NewExternalPort", fmt.Sprint(extPort)}, {"NewProtocol", "UDP"},
				})
				return err
			},
		}, nil
	}
	return nil, lastErr
}
