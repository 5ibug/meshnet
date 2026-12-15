package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
)

// 清空子网路由：命令行 --advertise-routes= 和桌面客户端清空输入框时，解析出来的是 nil 切片。
// 以前它会编码成 null，后台服务当成"不修改"，网段删不掉。
func TestPrefsClearRoutes(t *testing.T) {
	// 客户端发出的是 []，旧版后台服务也能识别为清空
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		json.NewEncoder(w).Encode(Status{})
	}))
	defer ts.Close()
	var cleared []netip.Prefix
	if _, err := (&LocalClient{Addr: strings.TrimPrefix(ts.URL, "http://")}).SetPrefs(context.Background(), Prefs{AdvertiseRoutes: &cleared}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"advertise_routes":[]`) {
		t.Fatalf("清空网段应发送空列表，实际 %s", body)
	}

	// 后台服务把旧客户端发来的 null 当作清空；没带这个字段才是不修改
	for in, want := range map[string]bool{`{"advertise_routes":null}`: true, `{"advertise_routes":[]}`: true, `{"accept_routes":true}`: false} {
		var p Prefs
		if err := json.Unmarshal([]byte(in), &p); err != nil {
			t.Fatal(err)
		}
		if got := p.AdvertiseRoutes != nil && len(*p.AdvertiseRoutes) == 0; got != want {
			t.Errorf("%s 解析为清空=%v，应为 %v", in, got, want)
		}
	}
	var p Prefs
	if err := json.Unmarshal([]byte(`{"advertise_routes":["192.168.1.0/24"]}`), &p); err != nil || p.AdvertiseRoutes == nil || len(*p.AdvertiseRoutes) != 1 {
		t.Fatalf("正常网段解析错误: %v %v", p.AdvertiseRoutes, err)
	}

	// 走完整流程：状态文件里的网段被清掉
	path := filepath.Join(t.TempDir(), "state.json")
	st := &State{Server: "http://127.0.0.1:1", AdvertiseRoutes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	b := NewBackend(Options{StatePath: path, Logf: t.Logf})
	var req Prefs
	if err := json.Unmarshal([]byte(`{"advertise_routes":null}`), &req); err != nil {
		t.Fatal(err)
	}
	if err := b.SetPrefs(req); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadState(path); len(got.AdvertiseRoutes) != 0 {
		t.Fatalf("网段没有被清掉: %v", got.AdvertiseRoutes)
	}
}
