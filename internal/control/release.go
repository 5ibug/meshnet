package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/5ibug/meshnet/internal/update"
)

// 版本发布：管理员在后台创建版本、上传各平台安装包（或填写外部下载地址）、发布；
// 首页展示最新版本的下载，客户端通过 /api/release/latest 检查更新。
// 安装包保存在 Options.ReleaseDir/<版本号>/<文件名>，经 /download/<版本号>/<文件名> 下载。

// platforms 是支持的安装包平台（顺序即首页、后台的展示顺序）。
// darwin-dmg 是 macOS 的拖拽安装镜像，只用于网页下载：客户端检查更新时按 darwin-arm64 等平台
// 请求，fileFor 会回落到 darwin 的 zip（应用内自动更新、后台服务自更新都解压 zip）。
// windows-*-setup 同理是 Windows 安装程序，只用于网页下载；自动更新用同架构的 zip。
// ios 是未签名的 ipa，用户用自己的付费开发者账号签名后安装（首页有签名说明）。
// android 是正式签名的 apk（包含 arm64 与 x86_64），应用检查更新时按 android-arm64 等平台请求。
// fnos-* 是飞牛私有云 fnOS 的应用包（fpk），在 fnOS 应用中心手动安装；只用于网页下载，
// 包里的客户端按 linux-* 检查更新，与这里的平台名不冲突。
var platforms = []struct{ ID, Name string }{
	{"darwin-dmg", "macOS 安装镜像（Intel 与 Apple 芯片通用）"},
	{"darwin", "macOS 压缩包（Intel 与 Apple 芯片通用，客户端自动更新用）"},
	{"windows-amd64-setup", "Windows x64 安装程序"},
	{"windows-arm64-setup", "Windows ARM64 安装程序"},
	{"windows-amd64", "Windows x64 压缩包（免安装，客户端自动更新用）"},
	{"windows-arm64", "Windows ARM64 压缩包（免安装，客户端自动更新用）"},
	{"linux-amd64", "Linux x86_64"},
	{"linux-arm64", "Linux ARM64"},
	{"fnos-x86", "飞牛 fnOS 应用（x86，手动安装）"},
	{"fnos-arm", "飞牛 fnOS 应用（ARM，手动安装）"},
	{"android", "Android 安装包（apk）"},
	{"ios", "iOS 安装包（未签名 ipa，需要自行签名）"},
}

func validPlatform(p string) bool {
	for _, x := range platforms {
		if x.ID == p {
			return true
		}
	}
	return false
}

const maxReleaseFile = 512 << 20

var safeFileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

type releaseFile struct {
	Platform string    `json:"platform"`
	Name     string    `json:"name"`
	Size     int64     `json:"size,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
	External string    `json:"external,omitempty"` // 外部下载地址；为空表示文件保存在本服务器
	Uploaded time.Time `json:"uploaded"`
}

type releaseRec struct {
	Version     string         `json:"version"`
	Notes       string         `json:"notes"`
	Force       bool           `json:"force,omitempty"`
	Published   bool           `json:"published"`
	Created     time.Time      `json:"created"`
	PublishedAt time.Time      `json:"published_at,omitempty"`
	Files       []*releaseFile `json:"files"`
}

func (r *releaseRec) file(platform string) *releaseFile {
	for _, f := range r.Files {
		if f.Platform == platform {
			return f
		}
	}
	return nil
}

// fileFor 返回适合某个客户端平台（如 darwin-arm64）的安装包：先找完全匹配，再找系统通用包（darwin）。
func (r *releaseRec) fileFor(platform string) *releaseFile {
	if f := r.file(platform); f != nil {
		return f
	}
	goos, _, _ := strings.Cut(platform, "-")
	return r.file(goos)
}

func (s *Server) releaseDir() string {
	if s.opts.ReleaseDir != "" {
		return s.opts.ReleaseDir
	}
	if s.opts.DataPath != "" {
		return filepath.Join(filepath.Dir(s.opts.DataPath), "releases")
	}
	return ""
}

func (s *Server) downloadURL(r *http.Request, rel *releaseRec, f *releaseFile) string {
	if f.External != "" {
		return f.External
	}
	return s.baseURL(r) + "/download/" + url.PathEscape(rel.Version) + "/" + url.PathEscape(f.Name)
}

// latestLocked 返回已发布的最高版本。
func (s *Server) latestLocked() *releaseRec {
	var best *releaseRec
	for _, r := range s.releases {
		if r.Published && (best == nil || update.Compare(r.Version, best.Version) > 0) {
			best = r
		}
	}
	return best
}

func (s *Server) sortedReleasesLocked(publishedOnly bool) []*releaseRec {
	var out []*releaseRec
	for _, r := range s.releases {
		if !publishedOnly || r.Published {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return update.Compare(out[i].Version, out[j].Version) > 0 })
	return out
}

func (s *Server) registerReleases() {
	s.mux.HandleFunc("GET /api/release/latest", s.handleLatestRelease)
	s.mux.HandleFunc("GET /api/releases", s.handlePublicReleases)
	s.mux.HandleFunc("GET /download/latest/{platform}", s.handleDownloadLatest)
	s.mux.HandleFunc("GET /download/{version}/{name}", s.handleDownload)

	s.mux.HandleFunc("GET /admin/api/releases", s.requireAdmin(s.adminListReleases))
	s.mux.HandleFunc("POST /admin/api/releases", s.requireAdmin(s.adminCreateRelease))
	s.mux.HandleFunc("PATCH /admin/api/releases/{version}", s.requireAdmin(s.adminUpdateRelease))
	s.mux.HandleFunc("DELETE /admin/api/releases/{version}", s.requireAdmin(s.adminDeleteRelease))
	s.mux.HandleFunc("PUT /admin/api/releases/{version}/files/{platform}", s.requireAdmin(s.adminUploadFile))
	s.mux.HandleFunc("DELETE /admin/api/releases/{version}/files/{platform}", s.requireAdmin(s.adminDeleteFile))
}

// ---------- 公开接口 ----------

func (s *Server) handleLatestRelease(w http.ResponseWriter, r *http.Request) {
	platform := r.URL.Query().Get("platform")
	s.mu.Lock()
	rel := s.latestLocked()
	if rel == nil {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	info := update.Info{
		Version:     rel.Version,
		Notes:       rel.Notes,
		Force:       rel.Force,
		PublishedAt: rel.PublishedAt,
		PageURL:     s.baseURL(r) + "/#download",
	}
	if f := rel.fileFor(platform); f != nil {
		info.URL, info.FileName, info.Size, info.SHA256 = s.downloadURL(r, rel, f), f.Name, f.Size, f.SHA256
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, info)
}

type publicFile struct {
	Platform string `json:"platform"`
	Label    string `json:"label"`
	Name     string `json:"name"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	URL      string `json:"url"`
}

type publicRelease struct {
	Version     string       `json:"version"`
	Notes       string       `json:"notes"`
	Force       bool         `json:"force,omitempty"`
	PublishedAt time.Time    `json:"published_at"`
	Files       []publicFile `json:"files"`
}

// handlePublicReleases 返回已发布的版本（新的在前，最多 20 个），供首页展示下载与更新日志。
func (s *Server) handlePublicReleases(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	rels := s.sortedReleasesLocked(true)
	if len(rels) > 20 {
		rels = rels[:20]
	}
	out := make([]publicRelease, 0, len(rels))
	for _, rel := range rels {
		pr := publicRelease{Version: rel.Version, Notes: rel.Notes, Force: rel.Force, PublishedAt: rel.PublishedAt, Files: []publicFile{}}
		for _, p := range platforms {
			if f := rel.file(p.ID); f != nil {
				pr.Files = append(pr.Files, publicFile{p.ID, p.Name, f.Name, f.Size, f.SHA256, s.downloadURL(r, rel, f)})
			}
		}
		out = append(out, pr)
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"releases": out})
}

func (s *Server) handleDownloadLatest(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	rel := s.latestLocked()
	var target string
	if rel != nil {
		if f := rel.fileFor(r.PathValue("platform")); f != nil {
			target = s.downloadURL(r, rel, f)
		}
	}
	s.mu.Unlock()
	if target == "" {
		http.Error(w, "没有该平台的安装包", http.StatusNotFound)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	version, name := r.PathValue("version"), r.PathValue("name")
	s.mu.Lock()
	rel := s.releases[version]
	var f *releaseFile
	if rel != nil && rel.Published {
		for _, x := range rel.Files {
			if x.Name == name && x.External == "" {
				f = x
			}
		}
	}
	dir := s.releaseDir()
	s.mu.Unlock()
	if f == nil || dir == "" || !safeFileName.MatchString(name) || !update.Valid(version) {
		http.NotFound(w, r)
		return
	}
	fh, err := os.Open(filepath.Join(dir, version, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	// 同一版本的文件不会变，允许缓存
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	if f.SHA256 != "" {
		h.Set("X-Checksum-SHA256", f.SHA256)
	}
	http.ServeContent(w, r, name, st.ModTime(), fh)
}

// ---------- 管理接口 ----------

type adminRelease struct {
	*releaseRec
	Files []adminReleaseFile `json:"files"`
}

type adminReleaseFile struct {
	Platform string       `json:"platform"`
	Label    string       `json:"label"`
	File     *releaseFile `json:"file,omitempty"`
	URL      string       `json:"url,omitempty"`
}

func (s *Server) adminListReleases(w http.ResponseWriter, r *http.Request, admin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []adminRelease{}
	for _, rel := range s.sortedReleasesLocked(false) {
		ar := adminRelease{releaseRec: rel}
		for _, p := range platforms {
			af := adminReleaseFile{Platform: p.ID, Label: p.Name}
			if f := rel.file(p.ID); f != nil {
				af.File, af.URL = f, s.downloadURL(r, rel, f)
			}
			ar.Files = append(ar.Files, af)
		}
		out = append(out, ar)
	}
	var latest string
	if l := s.latestLocked(); l != nil {
		latest = l.Version
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": out, "latest": latest, "uploads": s.releaseDir() != ""})
}

func (s *Server) adminCreateRelease(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Version string `json:"version"`
		Notes   string `json:"notes"`
		Force   bool   `json:"force"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	v := strings.TrimPrefix(strings.TrimSpace(req.Version), "v")
	if !update.Valid(v) {
		writeErr(w, http.StatusBadRequest, "版本号格式应为 1.2.3 或 1.2.3-beta.1")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releases[v] != nil {
		writeErr(w, http.StatusConflict, "版本 "+v+" 已存在")
		return
	}
	rel := &releaseRec{Version: v, Notes: strings.TrimSpace(req.Notes), Force: req.Force, Created: time.Now(), Files: []*releaseFile{}}
	s.releases[v] = rel
	s.eventLocked("admin", "", fmt.Sprintf("管理员 %s 创建了版本 %s（草稿）", admin, v))
	s.saveLocked()
	writeJSON(w, http.StatusOK, rel)
}

func (s *Server) adminUpdateRelease(w http.ResponseWriter, r *http.Request, admin string) {
	var req struct {
		Notes     *string `json:"notes"`
		Force     *bool   `json:"force"`
		Published *bool   `json:"published"`
	}
	if !decodeAdmin(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := s.releases[r.PathValue("version")]
	if rel == nil {
		writeErr(w, http.StatusNotFound, "版本不存在")
		return
	}
	if req.Notes != nil {
		rel.Notes = strings.TrimSpace(*req.Notes)
	}
	if req.Force != nil {
		rel.Force = *req.Force
	}
	if req.Published != nil && *req.Published != rel.Published {
		if *req.Published && len(rel.Files) == 0 {
			writeErr(w, http.StatusBadRequest, "请先上传至少一个安装包再发布")
			return
		}
		rel.Published = *req.Published
		if rel.Published {
			rel.PublishedAt = time.Now()
			s.eventLocked("admin", "", fmt.Sprintf("管理员 %s 发布了版本 %s", admin, rel.Version))
		} else {
			s.eventLocked("admin", "", fmt.Sprintf("管理员 %s 撤回了版本 %s", admin, rel.Version))
		}
	}
	s.saveLocked()
	writeJSON(w, http.StatusOK, rel)
}

func (s *Server) adminDeleteRelease(w http.ResponseWriter, r *http.Request, admin string) {
	v := r.PathValue("version")
	s.mu.Lock()
	rel := s.releases[v]
	if rel == nil {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "版本不存在")
		return
	}
	delete(s.releases, v)
	s.eventLocked("admin", "", fmt.Sprintf("管理员 %s 删除了版本 %s", admin, v))
	s.saveLocked()
	dir := s.releaseDir()
	s.mu.Unlock()
	if dir != "" && update.Valid(v) && filepath.IsLocal(v) {
		os.RemoveAll(filepath.Join(dir, v))
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminUploadFile 上传或登记某个平台的安装包：
//   - 请求体是文件内容（Content-Type: application/octet-stream），文件名放在 X-File-Name 请求头；
//   - 或者请求体是 JSON {"url": "https://..."}，登记外部下载地址（文件放在对象存储等处时使用）。
func (s *Server) adminUploadFile(w http.ResponseWriter, r *http.Request, admin string) {
	v, platform := r.PathValue("version"), r.PathValue("platform")
	if !validPlatform(platform) {
		writeErr(w, http.StatusBadRequest, "不支持的平台 "+platform)
		return
	}
	s.mu.Lock()
	rel := s.releases[v]
	dir := s.releaseDir()
	s.mu.Unlock()
	if rel == nil {
		writeErr(w, http.StatusNotFound, "版本不存在")
		return
	}

	var nf *releaseFile
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var req struct {
			URL    string `json:"url"`
			SHA256 string `json:"sha256"`
		}
		if !decodeAdmin(w, r, &req) {
			return
		}
		u, err := url.Parse(strings.TrimSpace(req.URL))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			writeErr(w, http.StatusBadRequest, "请填写 http:// 或 https:// 开头的下载地址")
			return
		}
		name := filepath.Base(u.Path)
		if !safeFileName.MatchString(name) {
			name = platform
		}
		// 服务器先把文件下载一遍，算出大小和校验值：首页要显示大小，客户端自动更新要核对校验值。
		size, sum, err := fetchExternal(r.Context(), u.String())
		if err != nil {
			writeErr(w, http.StatusBadRequest, "无法下载该地址："+err.Error())
			return
		}
		if want := strings.ToLower(strings.TrimSpace(req.SHA256)); want != "" && want != sum {
			writeErr(w, http.StatusBadRequest, "下载到的文件校验值是 "+sum+"，与填写的不一致")
			return
		}
		nf = &releaseFile{Platform: platform, Name: name, External: u.String(), Size: size, SHA256: sum, Uploaded: time.Now()}
	} else {
		name, _ := url.PathUnescape(r.Header.Get("X-File-Name"))
		if !safeFileName.MatchString(name) {
			writeErr(w, http.StatusBadRequest, "文件名只能包含字母、数字和 . _ - +")
			return
		}
		if dir == "" {
			writeErr(w, http.StatusBadRequest, "服务器没有配置安装包保存目录，只能填写外部下载地址")
			return
		}
		if !filepath.IsLocal(v) {
			writeErr(w, http.StatusBadRequest, "版本号无效")
			return
		}
		size, sum, err := saveUpload(filepath.Join(dir, v), name, http.MaxBytesReader(w, r.Body, maxReleaseFile))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeErr(w, http.StatusRequestEntityTooLarge, "文件太大（最大 512 MB）")
				return
			}
			writeErr(w, http.StatusInternalServerError, "保存文件失败："+err.Error())
			return
		}
		if size == 0 {
			writeErr(w, http.StatusBadRequest, "文件是空的")
			return
		}
		nf = &releaseFile{Platform: platform, Name: name, Size: size, SHA256: sum, Uploaded: time.Now()}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releases[v] != rel {
		writeErr(w, http.StatusConflict, "版本已被删除")
		return
	}
	var old *releaseFile
	files := rel.Files[:0]
	for _, f := range rel.Files {
		if f.Platform == platform {
			old = f
			continue
		}
		files = append(files, f)
	}
	rel.Files = append(files, nf)
	// 替换掉的旧文件如果不再被引用就删除
	if old != nil && old.External == "" && old.Name != nf.Name && dir != "" {
		used := false
		for _, f := range rel.Files {
			used = used || (f.External == "" && f.Name == old.Name)
		}
		if !used {
			os.Remove(filepath.Join(dir, v, old.Name))
		}
	}
	s.eventLocked("admin", "", fmt.Sprintf("管理员 %s 为版本 %s 上传了 %s 安装包 %s", admin, v, platform, nf.Name))
	s.saveLocked()
	writeJSON(w, http.StatusOK, nf)
}

// fetchExternal 下载外部地址的安装包，返回大小和 SHA-256（测试中替换）。
var fetchExternal = func(ctx context.Context, link string) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("返回 %s", res.Status)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(res.Body, maxReleaseFile+1))
	if err != nil {
		return 0, "", err
	}
	if n == 0 {
		return 0, "", errors.New("文件是空的")
	}
	if n > maxReleaseFile {
		return 0, "", errors.New("文件太大（最大 512 MB）")
	}
	if res.ContentLength >= 0 && n != res.ContentLength {
		return 0, "", fmt.Errorf("只下载到 %d / %d 字节", n, res.ContentLength)
	}
	return n, hex.EncodeToString(hash.Sum(nil)), nil
}

func saveUpload(dir, name string, body io.Reader) (int64, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, "", err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return 0, "", err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, "", err
	}
	if n == 0 {
		return 0, "", nil
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return 0, "", err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *Server) adminDeleteFile(w http.ResponseWriter, r *http.Request, admin string) {
	v, platform := r.PathValue("version"), r.PathValue("platform")
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := s.releases[v]
	if rel == nil || rel.file(platform) == nil {
		writeErr(w, http.StatusNotFound, "安装包不存在")
		return
	}
	var removed *releaseFile
	files := rel.Files[:0]
	for _, f := range rel.Files {
		if f.Platform == platform {
			removed = f
			continue
		}
		files = append(files, f)
	}
	rel.Files = files
	if len(rel.Files) == 0 && rel.Published {
		rel.Published = false
		s.eventLocked("admin", "", fmt.Sprintf("版本 %s 已没有安装包，自动撤回", v))
	}
	if dir := s.releaseDir(); dir != "" && removed.External == "" && update.Valid(v) {
		used := false
		for _, f := range rel.Files {
			used = used || (f.External == "" && f.Name == removed.Name)
		}
		if !used {
			os.Remove(filepath.Join(dir, v, removed.Name))
		}
	}
	s.saveLocked()
	w.WriteHeader(http.StatusNoContent)
}
