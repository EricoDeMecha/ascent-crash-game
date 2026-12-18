package main

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// web is the built game client: `npm run build` in web/ writes it here, so
// `go run ./cmd/dev` serves it without Node installed.
//
//go:embed web
var web embed.FS

// pageHandler serves the client. Vite names assets by content hash, so they
// are cached for a year; index.html is revalidated on every load so a new
// build shows up at once.
func pageHandler() http.Handler {
	page, _ := fs.Sub(web, "web")
	files := http.FileServerFS(page)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
