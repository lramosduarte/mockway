package ui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed assets/*
var embeddedAssets embed.FS

// Handler serves the embedded browser Web UI under uiPrefix, pointing it to apiBase.
func Handler(uiPrefix, apiBase string) http.Handler {
	uiPrefix = strings.TrimRight(uiPrefix, "/")
	apiBase = strings.TrimRight(apiBase, "/")

	sub, _ := fs.Sub(embeddedAssets, "assets")
	indexRaw, _ := fs.ReadFile(sub, "index.html")
	indexHTML := strings.ReplaceAll(string(indexRaw), "__MOCKWAY_API_BASE__", apiBase)
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if uiPrefix != "" {
			if p == uiPrefix {
				http.Redirect(w, r, uiPrefix+"/", http.StatusFound)
				return
			}
			p = strings.TrimPrefix(p, uiPrefix)
		}
		if p == "" || p == "/" || p == "/index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(indexHTML))
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = p
		fileServer.ServeHTTP(w, r2)
	})
}
