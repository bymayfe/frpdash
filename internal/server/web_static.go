package server

import (
	"io/fs"
	"net/http"
)

// staticHandler serves the embedded assets under /static/. File names are not
// content-hashed, so the cache lifetime is short (one hour).
func staticHandler(static fs.FS) http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		files.ServeHTTP(w, r)
	})
}
