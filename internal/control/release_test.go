package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/5ibug/meshnet/internal/update"
)

func TestReleases(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data.json")
	srv, err := New(Options{DataPath: data, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	srv.CreateUser("boss", "bosspass", false)
	srv.mu.Lock()
	srv.users["boss"].Admin = true
	srv.mu.Unlock()
	ts := httptest.NewServer(srv)
	defer ts.Close()
	a := newAdminClient(t, ts.URL)
	if code, _ := a.do("POST", "/admin/api/login", map[string]string{"user": "boss", "password": "bosspass"}, true); code != 200 {
		t.Fatalf("登录失败 %d", code)
	}

	// 没有发布任何版本时：检查更新返回无内容
	if info, err := update.Check(context.Background(), ts.URL, "0.1.0"); err != nil || info != nil {
		t.Fatalf("没有版本时应无更新: %v %v", info, err)
	}

	if code, _ := a.do("POST", "/admin/api/releases", map[string]any{"version": "abc"}, true); code != 400 {
		t.Fatalf("非法版本号应被拒绝，实际 %d", code)
	}
	if code, _ := a.do("POST", "/admin/api/releases", map[string]any{"version": "v0.2.0", "notes": "第一版"}, true); code != 200 {
		t.Fatalf("创建版本失败 %d", code)
	}
	if code, _ := a.do("POST", "/admin/api/releases", map[string]any{"version": "0.2.0"}, true); code != 409 {
		t.Fatalf("重复版本应冲突，实际 %d", code)
	}
	// 没有安装包不能发布
	if code, _ := a.do("PATCH", "/admin/api/releases/0.2.0", map[string]any{"published": true}, true); code != 400 {
		t.Fatalf("没有安装包时发布应失败，实际 %d", code)
	}

	upload := func(version, platform, name, body string, header bool) int {
		req, _ := http.NewRequest("PUT", ts.URL+"/admin/api/releases/"+version+"/files/"+platform, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-File-Name", name)
		if header {
			req.Header.Set(adminHeader, "1")
		}
		res, err := a.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := upload("0.2.0", "darwin", "MeshNet-macos.zip", "mac-bits", false); code != 403 {
		t.Fatalf("缺少防跨站请求头应被拒绝，实际 %d", code)
	}
	if code := upload("0.2.0", "darwin", "../evil.zip", "x", true); code != 400 {
		t.Fatalf("不安全的文件名应被拒绝，实际 %d", code)
	}
	if code := upload("0.2.0", "plan9", "x.zip", "x", true); code != 400 {
		t.Fatalf("未知平台应被拒绝，实际 %d", code)
	}
	if code := upload("0.2.0", "darwin", "MeshNet-macos.zip", "mac-bits", true); code != 200 {
		t.Fatalf("上传失败 %d", code)
	}
	if code := upload("0.2.0", "darwin-dmg", "MeshNet-macos.dmg", "dmg-bits", true); code != 200 {
		t.Fatalf("上传安装镜像失败 %d", code)
	}
	// 登记外部地址时服务器会下载一遍算大小和校验值，这里换成假的下载
	winSum := strings.Repeat("ab", 32)
	oldFetch := fetchExternal
	t.Cleanup(func() { fetchExternal = oldFetch })
	fetchExternal = func(_ context.Context, link string) (int64, string, error) {
		if link != "https://cdn.example.com/meshnet-windows-amd64.zip" {
			return 0, "", errors.New("返回 404 Not Found")
		}
		return 1234, winSum, nil
	}
	if code, _ := a.do("PUT", "/admin/api/releases/0.2.0/files/windows-amd64", map[string]any{"url": "https://cdn.example.com/missing.zip"}, true); code != 400 {
		t.Fatalf("下载不到的外部地址应被拒绝，实际 %d", code)
	}
	if code, _ := a.do("PUT", "/admin/api/releases/0.2.0/files/windows-amd64", map[string]any{"url": "https://cdn.example.com/meshnet-windows-amd64.zip", "sha256": strings.Repeat("0", 64)}, true); code != 400 {
		t.Fatalf("校验值不一致应被拒绝，实际 %d", code)
	}
	if code, _ := a.do("PUT", "/admin/api/releases/0.2.0/files/windows-amd64", map[string]any{"url": "https://cdn.example.com/meshnet-windows-amd64.zip"}, true); code != 200 {
		t.Fatalf("登记外部地址失败 %d", code)
	}
	if code := upload("0.2.0", "windows-amd64-setup", "MeshNet-Setup-windows-amd64.exe", "setup-bits", true); code != 200 {
		t.Fatalf("上传 Windows 安装程序失败 %d", code)
	}

	// 草稿不对外：下载 404、检查更新无结果
	if res, _ := http.Get(ts.URL + "/download/0.2.0/MeshNet-macos.zip"); res.StatusCode != 404 {
		t.Fatalf("草稿不应可下载，实际 %d", res.StatusCode)
	}
	if code, _ := a.do("PATCH", "/admin/api/releases/0.2.0", map[string]any{"published": true}, true); code != 200 {
		t.Fatalf("发布失败 %d", code)
	}

	// 检查更新：mac 客户端拿到通用安装包，旧版本有更新，同版本没有
	info, err := update.Latest(context.Background(), ts.URL, "0.1.0")
	if err != nil || info == nil || info.Version != "0.2.0" || info.Notes != "第一版" || !strings.HasPrefix(info.PageURL, ts.URL) {
		t.Fatalf("最新版本信息不对: %+v %v", info, err)
	}
	// mac 客户端检查更新拿到的是 zip（自动更新要解压它），不是网页下载用的安装镜像
	for _, p := range []string{"darwin-arm64", "darwin-amd64"} {
		res, err := http.Get(ts.URL + "/api/release/latest?platform=" + p)
		if err != nil {
			t.Fatal(err)
		}
		var li update.Info
		json.NewDecoder(res.Body).Decode(&li)
		res.Body.Close()
		if li.FileName != "MeshNet-macos.zip" {
			t.Fatalf("%s 的更新包 = %q，应为 zip", p, li.FileName)
		}
	}
	// Windows 客户端同理：检查更新拿到 zip，网页下载用安装程序
	if res, err := http.Get(ts.URL + "/api/release/latest?platform=windows-amd64"); err != nil {
		t.Fatal(err)
	} else {
		var li update.Info
		json.NewDecoder(res.Body).Decode(&li)
		res.Body.Close()
		if li.URL != "https://cdn.example.com/meshnet-windows-amd64.zip" {
			t.Fatalf("Windows 的更新包 = %q，应为 zip", li.URL)
		}
		if li.Size != 1234 || li.SHA256 != winSum {
			t.Fatalf("外部地址的大小和校验值没有记下: %d %q", li.Size, li.SHA256)
		}
	}
	if res, err := http.Get(ts.URL + "/download/latest/windows-amd64-setup"); err != nil {
		t.Fatal(err)
	} else {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(b) != "setup-bits" {
			t.Fatalf("安装程序下载不对: %d %q", res.StatusCode, b)
		}
	}
	res, err := http.Get(ts.URL + "/download/latest/darwin-dmg")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(res.Body); res.StatusCode != 200 || string(b) != "dmg-bits" {
		t.Fatalf("安装镜像下载不对: %d %q", res.StatusCode, b)
	}
	res.Body.Close()
	res, err = http.Get(ts.URL + "/api/releases")
	if err != nil {
		t.Fatal(err)
	}
	var pub struct {
		Releases []publicRelease `json:"releases"`
	}
	json.NewDecoder(res.Body).Decode(&pub)
	res.Body.Close()
	if len(pub.Releases) != 1 || len(pub.Releases[0].Files) < 2 || pub.Releases[0].Files[0].Platform != "darwin-dmg" || pub.Releases[0].Files[1].Platform != "darwin" {
		t.Fatalf("首页的安装包顺序不对: %+v", pub.Releases)
	}
	if got, _ := update.Check(context.Background(), ts.URL, "0.2.0"); got != nil {
		t.Fatalf("同版本不应提示更新")
	}
	if got, _ := update.Check(context.Background(), ts.URL, "0.1.9"); got == nil {
		t.Fatalf("旧版本应提示更新")
	}

	// 下载：内容和校验和一致
	res, err = http.Get(ts.URL + "/download/latest/darwin-arm64")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sum := sha256.Sum256([]byte("mac-bits"))
	if res.StatusCode != 200 || string(body) != "mac-bits" || res.Header.Get("X-Checksum-SHA256") != hex.EncodeToString(sum[:]) {
		t.Fatalf("下载内容不对: %d %q %s", res.StatusCode, body, res.Header.Get("X-Checksum-SHA256"))
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err = noRedirect.Get(ts.URL + "/download/latest/windows-amd64")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || res.Header.Get("Location") != "https://cdn.example.com/meshnet-windows-amd64.zip" {
		t.Fatalf("外部安装包应跳转，实际 %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := http.Get(ts.URL + "/download/latest/linux-arm64"); res.StatusCode != 404 {
		t.Fatalf("没有的平台应 404，实际 %d", res.StatusCode)
	}

	// 重启后版本记录仍在
	srv2, err := New(Options{DataPath: data, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	srv2.mu.Lock()
	rel := srv2.latestLocked()
	srv2.mu.Unlock()
	if rel == nil || rel.Version != "0.2.0" || len(rel.Files) != 4 {
		t.Fatalf("重启后版本记录丢失: %+v", rel)
	}

	// 删除版本同时删除文件
	if code, _ := a.do("DELETE", "/admin/api/releases/0.2.0", nil, true); code != 204 {
		t.Fatalf("删除版本失败 %d", code)
	}
	if res, _ := http.Get(ts.URL + "/download/0.2.0/MeshNet-macos.zip"); res.StatusCode != 404 {
		t.Fatalf("删除后不应可下载")
	}
	if info, _ := update.Latest(context.Background(), ts.URL, "0.1.0"); info != nil {
		t.Fatalf("删除后不应有最新版本")
	}

	// 首页可访问
	res, err = http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("首页不可访问: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
}

// 飞牛 fnOS 的应用包只用于网页下载：Linux 客户端检查更新时拿到的仍是 Linux 压缩包。
func TestFnOSPlatform(t *testing.T) {
	if !validPlatform("fnos-x86") || !validPlatform("fnos-arm") {
		t.Fatal("应支持 fnOS 平台")
	}
	r := &releaseRec{Files: []*releaseFile{
		{Platform: "fnos-x86", Name: "MeshNet-fnos-0.6.7-x86.fpk"},
		{Platform: "fnos-arm", Name: "MeshNet-fnos-0.6.7-arm.fpk"},
		{Platform: "linux-amd64", Name: "meshnet-linux-amd64.tar.gz"},
	}}
	if f := r.fileFor("linux-amd64"); f == nil || f.Platform != "linux-amd64" {
		t.Fatalf("Linux 更新包不对: %+v", f)
	}
	if f := r.fileFor("linux-arm64"); f != nil {
		t.Fatalf("没有 ARM Linux 包时不应给出 fnOS 包: %+v", f)
	}
	if f := r.fileFor("fnos-arm"); f == nil || f.Name != "MeshNet-fnos-0.6.7-arm.fpk" {
		t.Fatalf("fnOS ARM 下载不对: %+v", f)
	}
}
