package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// The route registry is built once, before the server starts. Only viewer
// source handlers register a window. None of the names comes from requests.
type dashboardRoutes struct {
	*http.ServeMux
	health map[string]*routeHealth
}

func (mux *dashboardRoutes) monitor(name string) *routeHealth {
	h := new(routeHealth)
	mux.health[name] = h
	return h
}

func routes() *dashboardRoutes {
	mux := &dashboardRoutes{ServeMux: http.NewServeMux(), health: make(map[string]*routeHealth)}
	registerAssets(mux.ServeMux)
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data := output{"version": strings.TrimSpace(buildVersion)}
		if values := r.Header.Values("X-Flodni-Health"); len(values) == 1 && values[0] == "1" {
			rows := make(map[string]routeSummary, len(mux.health))
			for name, h := range mux.health {
				rows[name] = h.snapshot()
			}
			data["routes"] = rows
		}
		_ = json.NewEncoder(w).Encode(data)
	})
	return mux
}

func newServer(password string, app http.Handler) http.Handler {
	// Keep the existing POST gate on the exact registered ServeMux handlers.
	if routes, ok := app.(*dashboardRoutes); ok {
		app = routes.ServeMux
	}
	wantUser := sha256.Sum256([]byte("viewer"))
	wantPassword := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
			"connect-src 'self'; img-src blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")

		if r.Method != http.MethodGet && !adminPost(app, r) {
			h.Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if r.URL.RequestURI() == "/healthz" {
			_, _ = w.Write([]byte("ok\n"))
			return
		}

		user, pass, ok := r.BasicAuth()
		gotUser := sha256.Sum256([]byte(user))
		gotPassword := sha256.Sum256([]byte(pass))
		match := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) &
			subtle.ConstantTimeCompare(gotPassword[:], wantPassword[:])
		if !ok || match != 1 || len(r.Header.Values("Authorization")) != 1 {
			h.Set("WWW-Authenticate", `Basic realm="Flodni Dashboard", charset="UTF-8"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		// Only literal paths are routed. Avoid ServeMux redirects reflecting input.
		if r.URL.RequestURI() != path.Clean(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del("Authorization")
		app.ServeHTTP(w, r)
	})
}

func sameOrigin(r *http.Request) bool {
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 0 && (len(sites) != 1 || (sites[0] != "same-origin" && sites[0] != "none")) {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 0 && (len(origins) != 1 || !strings.EqualFold(origins[0], "https://"+r.Host)) {
		return false
	}
	refs := r.Header.Values("Referer")
	if len(refs) == 0 {
		return true
	}
	ref, err := url.Parse(refs[0])
	return len(refs) == 1 && err == nil && ref.Scheme == "https" && ref.User == nil && strings.EqualFold(ref.Host, r.Host)
}
