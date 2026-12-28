package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	adminTestOrigin    = "https://example.com"
	adminTestHeader    = "Cf-Access-Jwt-Assertion"
	adminTestAssertion = "synthetic.assertion.signature"
)

func adminRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.SetBasicAuth("viewer", sample)
	r.Header.Set(adminTestHeader, adminTestAssertion)
	r.Header.Set("Cookie", "synthetic=private")
	r.Header.Set("X-Forwarded-For", "private")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if method == "POST" {
		r.Header.Set("Origin", adminTestOrigin)
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func adminFixture(t *testing.T, upstream http.HandlerFunc) http.Handler {
	t.Helper()
	resetSources(t)
	core := httptest.NewServer(upstream)
	t.Cleanup(core.Close)
	configure(t, "CORE", core.URL, "fl_"+strings.Repeat("a", 43))
	t.Setenv("DASHBOARD_ADMIN_ORIGIN", adminTestOrigin)
	t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", adminTestHeader)
	return configured(t)
}

func checkAdmin(t *testing.T, handler http.Handler, r *http.Request, want int) string {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	if rec.Code != want {
		t.Errorf("%s %s returned %d, want %d", r.Method, r.URL.Path, rec.Code, want)
	}
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Set-Cookie") != "" || h.Get("Location") != "" ||
		h.Get(adminTestHeader) != "" || want != 401 && h.Get("WWW-Authenticate") != "" ||
		strings.Contains(rec.Body.String(), "private") || strings.Contains(rec.Body.String(), adminTestAssertion) {
		t.Error("unsafe administration response")
	}
	return rec.Body.String()
}

func TestAdminConfiguration(t *testing.T) {
	resetSources(t)
	checkAdmin(t, configured(t), adminRequest("POST", "/api/admin/config", "{}"), 405)
	checkAdmin(t, configured(t), adminRequest("GET", "/api/admin/access", ""), 404)
	try := func(origin, header string, valid bool) {
		t.Helper()
		t.Setenv("DASHBOARD_ADMIN_ORIGIN", origin)
		t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", header)
		if err := registerSources(routes(), sample); (err == nil) != valid || err != nil && strings.Contains(err.Error(), "private") {
			t.Errorf("unexpected configuration result for %q %q", origin, header)
		}
	}
	try(adminTestOrigin, adminTestHeader, false)
	configure(t, "CORE", "http://core:8090", "fl_"+strings.Repeat("x", 43))
	for _, origin := range []string{"", "http://example.com", "https://private@example.com", "https://example.com/",
		"https://example.com:443", "https://example.com:0", "https://example.com/path", "https://example.com?",
		"https://example.com#private", "https://EXAMPLE.com", "https://example.com:00443"} {
		try(origin, adminTestHeader, false)
	}
	for _, header := range []string{"", "Host", "oRiGIN", "Authorization", "Content-Type", "Cookie", "Connection",
		"Proxy-Authorization", "X-Forwarded-Host", "Sec-Fetch-Site", "X-HTTP-Method-Override",
		"X-Example\nprivate", "X_Test_Assertion", "X-K-Jwt", "X-Forwarded-JWT", "X-Example:Assertion", "X-" + strings.Repeat("a", 128) + "-Jwt"} {
		try(adminTestOrigin, header, false)
	}
	try(adminTestOrigin, adminTestHeader, true)
	try("https://example.com:8443", "X-Test-Assertion", true)
}

func TestAdminRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path, request, response string
		code                            int
	}{
		{"GET", "access", "", "", 204},
		{"GET", "config", "", `{"api_token":"","plex":{"token":""},"auth_tokens_file":""}`, 200},
		{"POST", "config", `{"setting":1}`, "", 200},
		{"POST", "engine", `{"action":"get"}`, `{"DisableDHT":true}`, 200},
		{"POST", "engine", `{"action":"set","sets":{}}`, "", 200},
		{"POST", "restart", "{}", `{"ok":true}`, 200},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			var calls atomic.Int32
			handler := adminFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != tc.method || r.RequestURI != "/api/dashboard/admin/"+tc.path ||
					len(r.Header.Values(adminTestHeader)) != 1 || r.Header.Get(adminTestHeader) != adminTestAssertion {
					t.Error("unexpected Core request")
				}
				for _, name := range []string{"Authorization", "Cookie", "X-Forwarded-For", "Referer", "Accept-Encoding"} {
					if r.Header.Get(name) != "" {
						t.Errorf("forwarded %s", name)
					}
				}
				if tc.method == "POST" && (r.Header.Get("Origin") != "https://"+r.Host ||
					r.Header.Get("Sec-Fetch-Site") != "same-origin" || r.Header.Get("Content-Type") != "application/json") {
					t.Error("missing internal POST metadata")
				}
				if body, err := io.ReadAll(r.Body); err != nil || string(body) != tc.request {
					t.Error("wrong body")
				}
				w.Header().Set("Set-Cookie", "private")
				w.Header().Set(adminTestHeader, adminTestAssertion)
				if tc.response != "" {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
				}
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.response)
			})
			got := checkAdmin(t, handler, adminRequest(tc.method, "/api/admin/"+tc.path, tc.request), tc.code)
			if got != tc.response || calls.Load() != 1 {
				t.Error("wrong reply or call count")
			}
		})
	}
}

func TestAdminDenials(t *testing.T) {
	handler := adminFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("refused request reached Core") })
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"POST", "/api/admin/access", 405}, {"GET", "/api/admin/restart", 405}, {"PUT", "/api/admin/config", 405},
		{"GET", "/api/admin/config?", 404}, {"GET", "/api/admin/%63onfig", 404}, {"GET", "/api/admin/config/", 404},
		{"POST", "/api/core", 405}, {"POST", "/healthz", 405}, {"POST", "/api/admin/restart?private", 404},
	} {
		checkAdmin(t, handler, adminRequest(tc.method, tc.path, "{}"), tc.code)
	}
	for _, tc := range []struct {
		header string
		values []string
		code   int
	}{
		{"Authorization", nil, 401}, {adminTestHeader, nil, 403}, {adminTestHeader, []string{"invalid"}, 403},
		{adminTestHeader, []string{adminTestAssertion, adminTestAssertion}, 403},
		{adminTestHeader, []string{"a.b.c,a.b.c"}, 403}, {adminTestHeader, []string{"a.b." + strings.Repeat("x", 16<<10)}, 403},
		{"Origin", nil, 403}, {"Origin", []string{adminTestOrigin, adminTestOrigin}, 403}, {"Origin", []string{"https://other.invalid"}, 403},
		{"Sec-Fetch-Site", nil, 403}, {"Sec-Fetch-Site", []string{"none"}, 403}, {"Sec-Fetch-Site", []string{"cross-site"}, 403},
		{"Content-Type", nil, 415}, {"Content-Type", []string{"text/plain"}, 415},
		{"Content-Type", []string{"application/json", "application/json"}, 415}, {"Content-Encoding", []string{"gzip"}, 415},
	} {
		r := adminRequest("POST", "/api/admin/restart", "{}")
		r.Header.Del(tc.header)
		for _, v := range tc.values {
			r.Header.Add(tc.header, v)
		}
		checkAdmin(t, handler, r, tc.code)
	}
	for _, body := range []string{"", "null", "[]", "{}{}", "{", "{\"action\":1,\"action\":2}", "{\"key\":\"\xff\"}"} {
		checkAdmin(t, handler, adminRequest("POST", "/api/admin/config", body), 400)
	}
	for _, body := range []string{`{"action":"reset"}`, `{"action":"get","Action":"set"}`} {
		checkAdmin(t, handler, adminRequest("POST", "/api/admin/engine", body), 400)
	}
	r := adminRequest("GET", "/api/admin/config", "")
	r.Host = "other.invalid"
	checkAdmin(t, handler, r, 403)
	r = adminRequest("POST", "/api/admin/config", "{}"+strings.Repeat(" ", 1<<20))
	r.ContentLength = -1
	checkAdmin(t, handler, r, 413)
}

func TestAdminCoreFailure(t *testing.T) {
	for _, tc := range []struct {
		code       int
		kind, body string
		want       int
	}{
		{401, "text/plain", "private", 403}, {403, "text/plain", "private", 403}, {409, "text/plain", "private", 409},
		{500, "text/plain", "private", 502}, {307, "text/plain", "private", 502}, {200, "text/html", "private", 502},
		{200, "application/json", "{}" + strings.Repeat(" ", 1<<20), 502}, {200, "application/json", "[]", 502},
		{200, "application/json", `{"error":"private"} trailing`, 502},
		{200, "application/json", `{"api_token":"","plex":{"token":""}}`, 502},
		{200, "application/json", `{"api_token":"private","plex":{"token":""},"auth_tokens_file":""}`, 502},
		{200, "application/json", `{"api_token":"","plex":{"token":"private"},"auth_tokens_file":""}`, 502},
		{200, "application/json", `{"api_token":"","plex":{"token":""},"auth_tokens_file":"","auth_jwt":{}}`, 502},
		{200, "application/json", `{"api_token":"","plex":{"token":""},"auth_tokens_file":"private"}`, 502},
		{200, "application/json", `{"api_token":"","plex":{"token":""},"auth_tokens_file":"","value":"synthetic.assertion.signature"}`, 502},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			var calls atomic.Int32
			handler := adminFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/private")
				w.Header().Set("WWW-Authenticate", "Basic")
				w.Header().Set("Content-Type", tc.kind)
				w.WriteHeader(tc.code)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, tc.body)
			})
			checkAdmin(t, handler, adminRequest("GET", "/api/admin/config", ""), tc.want)
			if calls.Load() != 1 {
				t.Error("missing call or unexpected retry")
			}
		})
	}
}

func TestAdminCustomAssertionPerRequest(t *testing.T) {
	resetSources(t)
	const header = "X-Example-Jwt"
	var calls atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get(adminTestHeader) != "" {
			t.Error("another assertion forwarded")
		}
		if r.Header.Get(header) == adminTestAssertion {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(403)
		}
	}))
	t.Cleanup(core.Close)
	configure(t, "CORE", core.URL, "fl_"+strings.Repeat("a", 43))
	t.Setenv("DASHBOARD_ADMIN_ORIGIN", adminTestOrigin)
	t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", header)
	handler := configured(t)
	r := adminRequest("GET", "/api/admin/access", "")
	checkAdmin(t, handler, r, 403)
	r.Header.Set(header, adminTestAssertion)
	checkAdmin(t, handler, r, 204)
	r.Header.Set(header, "synthetic.refused.signature")
	checkAdmin(t, handler, r, 403)
	if calls.Load() != 2 {
		t.Error("wrong number of checks")
	}
}

func TestAdminEngineRefusesPrivateSettings(t *testing.T) {
	for _, key := range []string{"BlockListURL", "SslCert", "SslKey", "sslKEY"} {
		t.Run(key, func(t *testing.T) {
			handler := adminFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"DisableDHT":true,%q:"private"}`, key)
			})
			checkAdmin(t, handler, adminRequest("POST", "/api/admin/engine", `{"action":"get"}`), 502)
		})
	}
}

func TestAdminLimitBoundary(t *testing.T) {
	const limit = 1 << 20
	const config = `{"api_token":"","plex":{"token":""},"auth_tokens_file":""}`
	payload := config + strings.Repeat(" ", limit-len(config))
	handler := adminFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Get(adminTestHeader)) != 16<<10 {
			t.Error("assertion truncated")
		}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, payload)
			return
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != payload {
			t.Error("request truncated")
		}
	})
	for _, method := range []string{"GET", "POST"} {
		body, want := "", payload
		if method == "POST" {
			body, want = payload, ""
		}
		r := adminRequest(method, "/api/admin/config", body)
		r.Header.Set(adminTestHeader, "a.b."+strings.Repeat("c", (16<<10)-4))
		if checkAdmin(t, handler, r, 200) != want {
			t.Error("response truncated")
		}
	}
}

func TestAdminEffectiveSettings(t *testing.T) {
	const base = `{"api_token":"","plex":{"token":""},"auth_tokens_file":""}`
	const row = `{"saved":128,"running":256,"saved_source":"file","source":"env"}`
	const valid = `{"fields":{"read_ahead_budget_mb":` + row + `},"gostorm_url_env":true,"plex_url_env":false}`
	const header = "X-Flodni-Settings"
	for _, tc := range []struct {
		name, comparison string
		optIn, pass      bool
	}{
		{"valid", valid, true, true}, {"legacy Core", "", true, false}, {"legacy Dashboard", "", false, false},
		{"unknown field", strings.Replace(valid, "read_ahead_budget_mb", "api_token", 1), true, false},
		{"private value", strings.Replace(valid, "128", `"private"`, 1), true, false},
		{"bad source", strings.Replace(valid, "env", "private", 1), true, false},
		{"wrong type", strings.Replace(valid, "128", "false", 1), true, false},
		{"unexpected member", strings.Replace(valid, "128", `128,"url":"private"`, 1), true, false},
		{"duplicate", strings.Replace(valid, "128", `128,"saved":20`, 1), true, false},
		{"invalid bool", strings.Replace(valid, "true", `"private"`, 1), true, false},
		{"huge", strings.Replace(valid, "128", "9007199254740992", 1), true, false},
		{"empty", "null", true, false},
		{"oversized", strings.Replace(valid, "128", strings.Repeat(" ", 8<<10)+"128", 1), true, false},
		{"invalid override", strings.Replace(valid, "read_ahead_budget_mb", "metrics_port", 1), true, false},
		{"invalid log", strings.Replace(valid, "read_ahead_budget_mb", "log_level", 1), true, false},
		{"invalid toggle", strings.Replace(valid, "read_ahead_budget_mb", "hide_embedded_subtitles", 1), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := base
			if tc.comparison != "" {
				body = base[:len(base)-1] + `,"effective_settings":` + tc.comparison + `}`
			}
			handler := adminFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if (r.Header.Get(header) == "compare") != tc.optIn {
					t.Error("wrong comparison request")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			})
			r := adminRequest("GET", "/api/admin/config", "")
			if tc.optIn {
				r.Header.Set(header, "compare")
			}
			got := checkAdmin(t, handler, r, 200)
			if strings.Contains(got, "effective_settings") != tc.pass || tc.pass && got != body {
				t.Error("wrong comparison projection")
			}
		})
	}
}
