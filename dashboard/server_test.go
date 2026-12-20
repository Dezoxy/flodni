package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const sample = "example only: synthetic"

func TestDashboardRoutes(t *testing.T) {
	version, err := os.ReadFile("VERSION")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(sample, routes())
	tests := []struct {
		name, method, path, user, password string
		want                               int
	}{
		{"health", "GET", "/healthz", "", "", 200},
		{"health suffix", "GET", "/healthz/", "", "", 401},
		{"encoded health", "GET", "/%68ealthz", "", "", 401},
		{"no auth", "GET", "/api/version", "", "", 401},
		{"wrong account", "GET", "/api/version", "other", sample, 401},
		{"wrong password", "GET", "/api/version", "viewer", "wrong", 401},
		{"valid", "GET", "/api/version", "viewer", sample, 200},
		{"private unknown", "GET", "/", "", "", 401},
		{"no fallback", "GET", "/unknown", "viewer", sample, 404},
		{"no redirect", "GET", "//api/version", "viewer", sample, 404},
		{"no query", "GET", "/api/version?example", "viewer", sample, 404},
		{"post", "POST", "/api/version", "viewer", sample, 405},
		{"head", "HEAD", "/healthz", "", "", 405},
		{"options", "OPTIONS", "/healthz", "", "", 405},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.user != "" {
				req.SetBasicAuth(tc.user, tc.password)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			h := rec.Header()
			if h.Get("Cache-Control") != "no-store" || h.Get("X-Frame-Options") != "DENY" ||
				h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Content-Type-Options") != "nosniff" ||
				h.Get("Cross-Origin-Resource-Policy") != "same-origin" || h.Get("Access-Control-Allow-Origin") != "" {
				t.Error("unsafe response headers")
			}
			csp := h.Get("Content-Security-Policy")
			for _, rule := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'"} {
				if !strings.Contains(csp, rule) || strings.Contains(csp, "unsafe-") {
					t.Errorf("unexpected CSP: %s", csp)
				}
			}
			if strings.Contains(rec.Body.String(), sample) {
				t.Error("credential in response")
			}
			switch tc.want {
			case 200:
				if tc.path == "/healthz" {
					if rec.Body.String() != "ok\n" {
						t.Error("health must return only ok")
					}
				} else if h.Get("Content-Type") != "application/json" ||
					rec.Body.String() != "{\"version\":\""+strings.TrimSpace(string(version))+"\"}\n" {
					t.Error("expected only the embedded version as JSON")
				}
			case 401:
				if !strings.HasPrefix(h.Get("WWW-Authenticate"), "Basic ") {
					t.Error("missing Basic challenge")
				}
			case 405:
				if h.Get("Allow") != "GET" {
					t.Error("expected Allow: GET")
				}
			}
		})
	}
}

func TestDashboardRequestBoundary(t *testing.T) {
	server := newServer(sample, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("application received viewer credentials")
		}
		w.WriteHeader(204)
	}))
	tests := []struct {
		name    string
		headers http.Header
		want    int
	}{
		{"native", nil, 204},
		{"direct", http.Header{"Sec-Fetch-Site": {"none"}}, 204},
		{"same origin", http.Header{"Sec-Fetch-Site": {"same-origin"}, "Origin": {"https://example.org"}}, 204},
		{"cross site", http.Header{"Sec-Fetch-Site": {"cross-site"}}, 403},
		{"same site", http.Header{"Sec-Fetch-Site": {"same-site"}}, 403},
		{"insecure", http.Header{"Origin": {"http://example.org"}}, 403},
		{"sibling", http.Header{"Origin": {"https://other.example.org"}}, 403},
		{"local link", http.Header{"Referer": {"https://example.org/page"}}, 204},
		{"remote link", http.Header{"Referer": {"https://other.example.org/page"}}, 403},
		{"opaque", http.Header{"Origin": {"null"}}, 403},
		{"duplicate origins", http.Header{"Origin": {"https://example.org", "https://example.org"}}, 403},
		{"duplicate metadata", http.Header{"Sec-Fetch-Site": {"same-origin", "cross-site"}}, 403},
		{"duplicate auth", http.Header{"Authorization": {"Basic invalid"}}, 401},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "https://example.org/", nil)
			req.SetBasicAuth("viewer", sample)
			for key, values := range tc.headers {
				for _, value := range values {
					req.Header.Add(key, value)
				}
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if tc.want == 204 && req.Header.Get("Authorization") == "" {
				t.Error("incoming request modified")
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
