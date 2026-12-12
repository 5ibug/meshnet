package control

import "net/http"

// 首页：/ 是产品介绍与下载页（web/home/index.html），页面用到的样式、脚本、图片在 /assets/ 下。
func (s *Server) registerHome() {
	home := webHandler("/", "home")
	s.mux.Handle("GET /{$}", home)
	s.mux.Handle("GET /assets/", webHandler("/assets/", "home"))
	s.mux.HandleFunc("GET /download", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/#download", http.StatusFound)
	})
}
