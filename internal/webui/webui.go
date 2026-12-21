// Package webui serves the compiled single-page application embedded in the
// binary. The frontend build (web/) writes its output into internal/webui/dist.
package webui

import (
	"embed"
	"io/fs"
	"net/http"

	"github.com/aurimasniekis/go-x/spa"
)

//go:embed all:dist
var dist embed.FS

const fallbackHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Orbit</title></head>
<body style="background:#0F1115;color:#F3F4F6;font-family:system-ui;padding:2rem">
<h1>Orbit</h1><p>The web UI has not been built into this binary. Run <code>make web</code> and rebuild.
The API is available under <code>/api/v1</code>.</p></body></html>`

// Handler serves static assets and falls back to index.html for client-side
// routes. Hashed assets are cached immutably; index.html, the service worker
// and the manifest are revalidated on every use; other files are cached for
// an hour.
func Handler() http.Handler { return newHandler(spa.Sub(dist, "dist")) }

func newHandler(files fs.FS) http.Handler {
	h, err := spa.New(files,
		spa.WithRevalidate("sw.js", "manifest.webmanifest"),
		spa.WithNotBuilt(http.HandlerFunc(notBuilt)))
	if err != nil {
		panic(err) // the options are constants and the tree is embedded
	}
	return h
}

func notBuilt(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(fallbackHTML))
}
