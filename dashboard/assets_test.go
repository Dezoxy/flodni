package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDashboardAssets(t *testing.T) {
	t.Setenv("DASHBOARD_ADMIN_ORIGIN", "")
	t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", "")
	server := newServer(sample, routes())
	for path, mime := range map[string]string{
		"/":        "text/html",
		"/app.mjs": "text/javascript", "/style.css": "text/css",
		"/share.mjs":    "text/javascript",
		"/overview.mjs": "text/javascript", "/overview.css": "text/css",
		"/live-network.mjs": "text/javascript", "/live-network.css": "text/css",
		"/playback.mjs": "text/javascript", "/playback.css": "text/css",
		"/reliability.mjs": "text/javascript", "/reliability.css": "text/css",
		"/cache.mjs": "text/javascript", "/cache.css": "text/css",
		"/usenet.mjs": "text/javascript", "/usenet.css": "text/css",
		"/trends.mjs": "text/javascript", "/trends.css": "text/css",
		"/movies-tv.mjs": "text/javascript", "/movies-tv.css": "text/css",
		"/imports.mjs": "text/javascript", "/imports.css": "text/css",
		"/settings.mjs": "text/javascript", "/settings.css": "text/css",
	} {
		t.Run(path, func(t *testing.T) {
			filename := path
			if path == "/" {
				filename = "/index.html"
			}
			want, err := os.ReadFile("web" + filename)
			if err != nil {
				t.Fatal(err)
			}
			for _, request := range []struct {
				method string
				auth   bool
				site   string
				status int
			}{
				{"GET", false, "same-origin", 401}, {"GET", true, "same-origin", 200},
				{"GET", true, "cross-site", 403}, {"HEAD", true, "same-origin", 405},
			} {
				req := httptest.NewRequest(request.method, path, nil)
				req.Header.Set("Sec-Fetch-Site", request.site)
				if request.auth {
					req.SetBasicAuth("viewer", sample)
				}
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != request.status || bytes.Equal(rec.Body.Bytes(), want) != (request.status == 200) {
					t.Fatalf("unexpected asset response %d, want %d", rec.Code, request.status)
				}
				h := rec.Header()
				if request.status == 200 && h.Get("Content-Type") != mime+"; charset=utf-8" {
					t.Errorf("incorrect MIME type %q", h.Get("Content-Type"))
				}
				if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
					!strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") {
					t.Error("assets must retain the application policy")
				}
			}
		})
	}
}

func TestSettingsDiscovery(t *testing.T) {
	t.Setenv("DASHBOARD_ADMIN_ORIGIN", "")
	t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", "")
	for _, enabled := range []bool{false, true} {
		if enabled {
			t.Setenv("DASHBOARD_ADMIN_ORIGIN", "https://example.com")
			t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", "X-Test-Assertion")
		}
		req := httptest.NewRequest("GET", "/", nil)
		req.SetBasicAuth("viewer", sample)
		rec := httptest.NewRecorder()
		newServer(sample, routes()).ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != 200 || strings.Contains(body, `data-admin="enabled"`) != enabled ||
			strings.Contains(body, "example.com") || strings.Contains(body, "X-Test-Assertion") {
			t.Errorf("unexpected shell marker for admin enabled=%t", enabled)
		}
	}
}

func TestDashboardLiteralRoutes(t *testing.T) {
	server := newServer(sample, routes())
	for _, path := range []string{
		"/index.html", "/web/", "/web/app.mjs", "/app.mjs/", "/app.mjs?", "/app.mjs?x=y", "/%61pp.mjs",
		"/?query", "/../app.mjs", "/VERSION", "/assets.go", "/unknown", "/api/unknown", "/imports",
		"/web/cache.mjs", "/playback.css?theme=dark", "/movies-tv/", "/trends.mjs/",
		"/web-test/shell.test.mjs", "/style.css.map", "/App.mjs",
	} {
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("viewer", sample)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != 404 || rec.Header().Get("Location") != "" {
			t.Errorf("unexpected route %q returned %d", path, rec.Code)
		}
	}
}
