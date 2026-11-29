package api

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) staticWebHandler() http.Handler {
	files := http.FileServer(http.Dir(s.webRoot))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			landingPath := filepath.Join(s.webRoot, "landing.html")
			if info, err := os.Stat(landingPath); err == nil && info.Mode().IsRegular() {
				http.ServeFile(w, r, landingPath)
				return
			}
			path = "index.html"
		}
		if strings.HasPrefix(path, "v1/") || path == "healthz" || path == "readyz" || path == "metrics" {
			http.NotFound(w, r)
			return
		}
		if !fs.ValidPath(path) {
			http.NotFound(w, r)
			return
		}
		if path == "app" || strings.HasPrefix(path, "app/") {
			http.ServeFile(w, r, filepath.Join(s.webRoot, "index.html"))
			return
		}
		fullPath := filepath.Join(s.webRoot, filepath.FromSlash(path))
		if info, err := os.Stat(fullPath); err == nil && info.Mode().IsRegular() {
			files.ServeHTTP(w, r)
			return
		}
		if filepath.Ext(path) != "" {
			http.NotFound(w, r)
			return
		}
		indexPath := filepath.Join(s.webRoot, "index.html")
		info, err := os.Stat(indexPath)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, indexPath)
	})
}
