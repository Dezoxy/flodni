package main

import (
	"bytes"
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
	//go:embed web/share.mjs
	shareJS []byte
	//go:embed web/overview.css
	overviewCSS []byte
	//go:embed web/overview.mjs
	overviewJS []byte
	//go:embed web/live-network.css
	networkCSS []byte
	//go:embed web/live-network.mjs
	networkJS []byte
	//go:embed web/playback.css
	playbackCSS []byte
	//go:embed web/playback.mjs
	playbackJS []byte
	//go:embed web/reliability.css
	reliabilityCSS []byte
	//go:embed web/reliability.mjs
	reliabilityJS []byte
	//go:embed web/cache.css
	cacheCSS []byte
	//go:embed web/cache.mjs
	cacheJS []byte
	//go:embed web/usenet.css
	usenetCSS []byte
	//go:embed web/usenet.mjs
	usenetJS []byte
	//go:embed web/trends.css
	trendsCSS []byte
	//go:embed web/trends.mjs
	trendsJS []byte
	//go:embed web/movies-tv.css
	moviesTVCSS []byte
	//go:embed web/movies-tv.mjs
	moviesTVJS []byte
	//go:embed web/imports.css
	importsCSS []byte
	//go:embed web/imports.mjs
	importsJS []byte
	//go:embed web/settings.css
	settingsCSS []byte
	//go:embed web/settings.mjs
	settingsJS []byte
)

func registerAssets(mux *http.ServeMux) {
	asset := func(path, mime string, body []byte) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mime+"; charset=utf-8")
			_, _ = w.Write(body)
		})
	}
	page := indexHTML
	if adminConfigured() {
		// Discovery only. A successful access check admits the view, and
		// every settings request requires independent authorization.
		page = bytes.Replace(page, []byte("<html "), []byte(`<html data-admin="enabled" `), 1)
	}
	asset("/{$}", "text/html", page)
	asset("/style.css", "text/css", shellCSS)
	asset("/app.mjs", "text/javascript", shellJS)
	asset("/overview.css", "text/css", overviewCSS)
	asset("/share.mjs", "text/javascript", shareJS)
	asset("/overview.mjs", "text/javascript", overviewJS)
	asset("/live-network.css", "text/css", networkCSS)
	asset("/live-network.mjs", "text/javascript", networkJS)
	asset("/playback.css", "text/css", playbackCSS)
	asset("/playback.mjs", "text/javascript", playbackJS)
	asset("/reliability.css", "text/css", reliabilityCSS)
	asset("/reliability.mjs", "text/javascript", reliabilityJS)
	asset("/cache.css", "text/css", cacheCSS)
	asset("/cache.mjs", "text/javascript", cacheJS)
	asset("/usenet.css", "text/css", usenetCSS)
	asset("/usenet.mjs", "text/javascript", usenetJS)
	asset("/trends.css", "text/css", trendsCSS)
	asset("/trends.mjs", "text/javascript", trendsJS)
	asset("/movies-tv.css", "text/css", moviesTVCSS)
	asset("/movies-tv.mjs", "text/javascript", moviesTVJS)
	asset("/imports.css", "text/css", importsCSS)
	asset("/imports.mjs", "text/javascript", importsJS)
	asset("/settings.css", "text/css", settingsCSS)
	asset("/settings.mjs", "text/javascript", settingsJS)
}
