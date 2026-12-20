package main

import (
	_ "embed"
	"net/http"
)

// Only assets selected for registered views enter the binary. The root
// uses ServeMux's end marker so no unknown path can fall back to HTML.
var (
	//go:embed web/index.html
	indexHTML []byte
	//go:embed web/style.css
	shellCSS []byte
	//go:embed web/app.mjs
	shellJS []byte
	//go:embed web/live-network.css
	networkCSS []byte
	//go:embed web/live-network.mjs
	networkJS []byte
	//go:embed web/imports.css
	importsCSS []byte
	//go:embed web/imports.mjs
	importsJS []byte
)

func registerAssets(mux *http.ServeMux) {
	asset := func(path, mime string, body []byte) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mime+"; charset=utf-8")
			_, _ = w.Write(body)
		})
	}
	asset("/{$}", "text/html", indexHTML)
	asset("/style.css", "text/css", shellCSS)
	asset("/app.mjs", "text/javascript", shellJS)
	asset("/live-network.css", "text/css", networkCSS)
	asset("/live-network.mjs", "text/javascript", networkJS)
	asset("/imports.css", "text/css", importsCSS)
	asset("/imports.mjs", "text/javascript", importsJS)
}
