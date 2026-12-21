package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const coreJSON = `{"version":"v2026.12.0","uptime_seconds":123,"open_sessions":0,"memory":{"used_bytes":0,"active_bytes":0,"budget_bytes":4096,"entries":0},"swarm":{"age_seconds":5,"active":1,"peers":2,"seeders":null,"rate_bps":100}}`
const jobJSON = `{"app":"sonarr","protocol":"usenet","title":"Épisode S01E02E03E04 1080p","stage":"failed","outcome":"unknown","reason":"rejected","detail":"archive_header.checksum"}`
const bridgeJSON = `{"version":"2026.12.1","total_jobs":1,"truncated":false,"jobs":[` + jobJSON + `]}`

func resetSources(t *testing.T) {
	t.Helper()
	t.Setenv("DASHBOARD_ADMIN_ORIGIN", "")
	t.Setenv("DASHBOARD_ADMIN_ASSERTION_HEADER", "")
	for _, name := range []string{"CORE", "BRIDGE"} {
		t.Setenv("DASHBOARD_"+name+"_URL", "")
		t.Setenv("DASHBOARD_"+name+"_TOKEN_FILE", "")
	}
}

func configure(t *testing.T, name, origin, token string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic-token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DASHBOARD_"+name+"_URL", origin)
	t.Setenv("DASHBOARD_"+name+"_TOKEN_FILE", path)
}

func configured(t *testing.T) http.Handler {
	t.Helper()
	mux := routes()
	if err := registerSources(mux, sample); err != nil {
		t.Fatal(err)
	}
	return newServer(sample, mux)
}

func viewer(ctx context.Context, handler http.Handler, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.SetBasicAuth("viewer", sample)
	r.Header.Set("Cookie", "synthetic=private")
	r.Header.Set("X-Forwarded-For", "private")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Origin", "https://example.com")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	return rec
}

func TestSourceConfig(t *testing.T) {
	resetSources(t)
	core := "fl_" + strings.Repeat("a-_9", 10) + "abc"
	bridge := strings.Repeat("b", 32)
	for _, name := range []string{"core", "bridge"} {
		if got := viewer(t.Context(), configured(t), "/api/"+name); got.Code != 404 {
			t.Fatal("unconfigured source should be absent")
		}
	}
	reject := func(password string) {
		t.Helper()
		err := registerSources(routes(), password)
		if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), core) ||
			strings.Contains(err.Error(), "synthetic-token") {
			t.Fatalf("invalid configuration must fail with a fixed message")
		}
	}
	for _, origin := range []string{"", "core", "http://", "ftp://core", "http://private@core",
		"https://core/api", "https://core/%2e", "https://core?", "https://core#", "http://core:0", "http://core:",
		"http://core:66000", "http://[::1%25zone]", "https://core#private", "https://core?private", "http://bad..name"} {
		configure(t, "CORE", origin, core)
		reject(sample)
	}
	for _, token := range []string{"", "fl_" + strings.Repeat("!", 43), core + "a", core[:45], core + "\n"} {
		configure(t, "CORE", "http://core", token)
		reject(sample)
	}
	configure(t, "CORE", "https://core", core)
	reject(core)
	t.Setenv("DASHBOARD_CORE_TOKEN_FILE", "")
	reject(sample)
	t.Setenv("DASHBOARD_CORE_TOKEN_FILE", filepath.Join(t.TempDir(), "private"))
	reject(sample)
	configure(t, "CORE", "https://core", core)
	for _, token := range []string{"", bridge[:31], bridge + " ", bridge + "\r", bridge + "\n", strings.Repeat("b", 4097), core} {
		configure(t, "BRIDGE", "http://bridge:8081", token)
		reject(sample)
	}
	configure(t, "BRIDGE", "https://CORE:443/", bridge)
	reject(sample)
	configure(t, "BRIDGE", "http://[::1]:8081/", bridge)
	reject(bridge)
	configured(t)
	configure(t, "BRIDGE", "http://bridge:8081", strings.Repeat("!", 4096))
	configured(t)
}

func TestSourceIsolation(t *testing.T) {
	resetSources(t)
	var calls atomic.Int32
	for _, tc := range []struct{ name, token, body string }{
		{"CORE", "fl_" + strings.Repeat("a", 43), coreJSON},
		{"BRIDGE", strings.Repeat("b", 32), bridgeJSON},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != "GET" || r.RequestURI != "/api/dashboard/v1" || r.Header.Get("Authorization") != "Bearer "+tc.token {
				t.Error("unexpected source request")
			}
			for _, name := range []string{"Origin", "Cookie", "X-Forwarded-For", "Sec-Fetch-Site", "Accept-Encoding"} {
				if r.Header.Get(name) != "" {
					t.Errorf("forwarded %s", name)
				}
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Set-Cookie", "private")
			_, _ = fmt.Fprint(w, strings.ReplaceAll(tc.body, "{", `{"private":true,`))
		}))
		t.Cleanup(server.Close)
		configure(t, tc.name, server.URL, tc.token)
		handler := configured(t)
		path := "/api/" + strings.ToLower(tc.name)
		start := calls.Load()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
		viewer(t.Context(), handler, path+"?private")
		viewer(t.Context(), handler, "/healthz")
		if calls.Load() != start {
			t.Error("unexpected upstream call")
		}
		got := viewer(t.Context(), handler, path)
		if calls.Load() != start+1 || got.Code != 200 || got.Header().Get("Content-Type") != "application/json" ||
			got.Header().Get("Set-Cookie") != "" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("bad projection status %d", got.Code)
		}
		var want any
		if err := json.Unmarshal([]byte(tc.body), &want); err != nil {
			t.Fatal(err)
		}
		expected, _ := json.Marshal(want)
		if strings.TrimSpace(got.Body.String()) != string(expected) {
			t.Error("unexpected projected fields")
		}
	}
}

func TestSourceFailure(t *testing.T) {
	resetSources(t)
	var redirects atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirects.Add(1) }))
	defer target.Close()
	for _, tc := range []struct {
		status     int
		kind, body string
	}{
		{302, "application/json", coreJSON}, {401, "application/json", "private"}, {200, "text/html", coreJSON},
		{200, "application/json", coreJSON + strings.Repeat(" ", 256<<10)}, {200, "application/json", coreJSON + " private"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", target.URL+"/private")
			w.Header().Set("Content-Type", tc.kind)
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		configure(t, "CORE", server.URL, "fl_"+strings.Repeat("a", 43))
		got := viewer(t.Context(), configured(t), "/api/core")
		server.Close()
		if got.Code != 502 || strings.Contains(got.Body.String(), "private") || got.Header().Get("Location") != "" {
			t.Error("failed source should return a fixed gateway error")
		}
	}
	if redirects.Load() != 0 {
		t.Fatal("redirect followed")
	}
}

func TestSourceCancellationAndLimit(t *testing.T) {
	resetSources(t)
	entered := make(chan struct{}, 5)
	closed := make(chan struct{}, 5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done()
		closed <- struct{}{}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	configure(t, "CORE", server.URL, "fl_"+strings.Repeat("a", 43))
	handler := configured(t)
	done := make(chan int, 5)
	for range 4 {
		go func() { done <- viewer(ctx, handler, "/api/core").Code }()
	}
	wait := func(ch chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("source blocked")
		}
	}
	for range 4 {
		wait(entered)
	}
	go func() { done <- viewer(ctx, handler, "/api/core").Code }()
	select {
	case code := <-done:
		if code != 502 {
			t.Errorf("status %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("saturated source queued")
	}
	cancel()
	for range 4 {
		wait(closed)
		<-done
	}
}

func TestTitlePrivacy(t *testing.T) {
	secret := "synthetic private"
	for _, title := range []string{"", "   ", "10.1.2.3", "épisode\nline", "../private", "Episode 10 1 2 3",
		"https://private", "Tracker private", "private_token", "Bearer private", "Episode [deadbeef]",
		"Episode " + secret, "Episode " + base64.StdEncoding.EncodeToString([]byte("viewer:"+secret)),
		strings.Repeat("é", 81), strings.Repeat("f", 40), "Episode\u202e"} {
		if safeTitle(title, []string{secret, base64.StdEncoding.EncodeToString([]byte("viewer:" + secret))}) != "Hidden title" {
			t.Error("unsafe title exposed")
		}
	}
	for _, title := range []string{"Épisode S01E02E03E04 1080p", "Film (2025)", strings.Repeat("é", 80)} {
		if safeTitle(title, nil) != title {
			t.Error("safe title changed")
		}
	}
}

func TestSourceVersions(t *testing.T) {
	for _, tc := range []struct {
		input, core, bridge string // Empty expected output means rejection.
	}{
		{"core-v2026.12.29", "v2026.12.29", ""},
		{"core-v2027.1.0", "v2027.1.0", ""},
		{"core-v2027.1.1234567890", "v2027.1.1234567890", ""},
		{"v2026.12.29", "v2026.12.29", ""},
		{"2026.12.29", "2026.12.29", "2026.12.29"},
		{"dev", "dev", ""},
		{"dev-" + strings.Repeat("a", 40), "dev", ""},
		{"bridge-v2026.12.29", "", ""},
		{"dashboard-v2026.12.29", "", ""},
		{"core-2026.12.29", "", ""},
		{"core-dev", "", ""},
		{"core-dev-" + strings.Repeat("a", 40), "", ""},
		{"core-vv2026.12.29", "", ""},
		{"core-v2026.01.29", "", ""},
		{"core-v2026.13.29", "", ""},
		{"core-v2026.12.01", "", ""},
		{"core-v2026.12.12345678901", "", ""},
		{"core-v2026.12.29-extra", "", ""},
	} {
		for _, bridge := range []bool{false, true} {
			body, old, want := coreJSON, "v2026.12.0", tc.core
			if bridge {
				body, old, want = bridgeJSON, "2026.12.1", tc.bridge
			}
			got, ok := project([]byte(strings.Replace(body, old, tc.input, 1)), bridge, nil)
			if ok != (want != "") || ok && string(object(got)["version"]) != `"`+want+`"` {
				t.Errorf("unexpected projection for %q, bridge=%t", tc.input, bridge)
			}
		}
	}
}

func TestSourceShape(t *testing.T) {
	for _, tc := range []struct{ body, old, new string }{
		{coreJSON, `"seeders":null,`, ""}, {coreJSON, `"active":1`, `"active":null`},
		{coreJSON, `"active":1`, `"Active":1`}, {coreJSON, `"active":1`, `"active":1,"active":2`},
		{coreJSON, `"rate_bps":100`, `"rate_bps":-1`}, {coreJSON, `"open_sessions":0`, `"open_sessions":0.1`},
		{coreJSON, `"open_sessions":0`, `"open_sessions":"0"`}, {coreJSON, `"used_bytes":0,`, ""},
		{coreJSON, "v2026.12.0", "private"}, {coreJSON, `"swarm"`, `"other"`},
		{bridgeJSON, `"total_jobs":1`, `"total_jobs":2`}, {bridgeJSON, `"truncated":false`, `"truncated":true`},
		{bridgeJSON, `"truncated":false`, `"truncated":null`}, {bridgeJSON, "sonarr", "private"},
		{bridgeJSON, "usenet", "torrent"}, {bridgeJSON, "unknown", "imported"}, {bridgeJSON, "rejected", "none"},
		{bridgeJSON, "archive_header.checksum", "archive_header.samples_only"}, {bridgeJSON, "archive_header.checksum", "private"},
		{bridgeJSON, `"title"`, `"hash"`}, {bridgeJSON, "2026.12.1", "private"},
	} {
		if _, ok := project([]byte(strings.Replace(tc.body, tc.old, tc.new, 1)), tc.body == bridgeJSON, nil); ok {
			t.Errorf("accepted invalid %q", tc.new)
		}
	}
	noSwarm := coreJSON[:strings.Index(coreJSON, `"swarm"`)] + `"swarm":null}`
	for _, body := range []string{noSwarm, strings.Replace(coreJSON, `"seeders":null`, `"seeders":0`, 1),
		strings.Replace(coreJSON, "v2026.12.0", "dev-"+strings.Repeat("a", 40), 1)} {
		got, ok := project([]byte(body), false, nil)
		if !ok || strings.Contains(string(got), "dev-") || strings.Contains(body, `"swarm":null`) != strings.Contains(string(got), `"swarm":null`) {
			t.Error("wrong Core projection")
		}
	}
	for _, n := range []int{0, 1, 200, 201} {
		rows := make([]string, n)
		for i := range rows {
			rows[i] = jobJSON
		}
		body := fmt.Sprintf(`{"version":"2026.12.1","total_jobs":%d,"truncated":%t,"jobs":[%s]}`, n, n > 200, strings.Join(rows, ","))
		if _, ok := project([]byte(body), true, nil); ok != (n <= 200) {
			t.Errorf("unexpected result for %d rows", n)
		}
		if n == 200 {
			body = strings.Replace(strings.Replace(body, `"total_jobs":200`, `"total_jobs":201`, 1), "false", "true", 1)
			if _, ok := project([]byte(body), true, nil); !ok {
				t.Error("valid truncation rejected")
			}
		}
	}
}

func TestCoreSessions(t *testing.T) {
	const session = `{"title":"Test S01E02","source":"torrent","size_bytes":10,"bytes_served":0,"reads":0,"failed_reads":0,"stalls":0,"stalls_after_seek":0,"max_stall_ms":0,"confirmed":false,"session_age_seconds":1,"first_byte_ms":null,"ahead_bytes":null,"player_offset":0,"frontier_offset":0,"last_read_offset":0,"peers":null,"seeders":null,"rate_bps":null,"hash":"private"}`
	for _, tc := range []struct {
		rows  string
		valid bool
	}{
		{"[]", true}, {"[" + session + "]", true}, {"null", false},
		{"[" + strings.Replace(session, `"confirmed":false,`, "", 1) + "]", false},
		{"[" + strings.Replace(session, `"peers":null,`, "", 1) + "]", false},
		{"[" + strings.Replace(session, "torrent", "private", 1) + "]", false},
		{"[" + strings.Repeat(session+",", 63) + session + "]", true},
		{"[" + strings.Repeat(session+",", 64) + session + "]", false},
	} {
		body := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":64,"sessions_visible":true,"sessions":`+tc.rows, 1)
		out, ok := project([]byte(body), false, nil)
		if ok != tc.valid || strings.Contains(string(out), "private") || ok && !strings.Contains(string(out), `"sessions":[`) {
			t.Errorf("unexpected sessions projection, valid=%v", tc.valid)
		}
	}
	for _, title := range []string{"Film prefixdeadbeefsuffix", "Episode [test]"} {
		row := strings.Replace(session, "Test S01E02", title, 1)
		body := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1,"sessions_visible":true,"sessions":[`+row+`]`, 1)
		got, ok := project([]byte(body), false, nil)
		if !ok || !strings.Contains(string(got), `"title":"Hidden title"`) {
			t.Error("unsafe Core session title was not hidden")
		}
	}
	out, ok := project([]byte(coreJSON), false, nil)
	if !ok || strings.Contains(string(out), `"sessions":`) {
		t.Error("absent sessions should stay absent")
	}
}

func TestSessionVisibility(t *testing.T) {
	for _, tc := range []struct {
		extra string
		ok    bool
	}{
		{`"sessions_visible":false,"sessions":[]`, true},
		{`"sessions_visible":true`, false}, {`"sessions":[]`, false},
		{`"sessions_visible":false,"sessions":[{}]`, false},
	} {
		got, ok := project([]byte(strings.Replace(coreJSON, "{", "{"+tc.extra+",", 1)), false, nil)
		if ok != tc.ok || ok && !strings.Contains(string(got), `"sessions_visible":false`) {
			t.Fatal("session visibility mismatch")
		}
	}
}

func TestSourceTimeout(t *testing.T) {
	resetSources(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	configure(t, "BRIDGE", server.URL, strings.Repeat("b", 32))
	mux := routes()
	if err := registerSources(mux, sample); err != nil {
		t.Fatal(err)
	}
	handler, _ := mux.Handler(httptest.NewRequest("GET", "/api/bridge", nil))
	client := handler.(*source).client
	transport := client.Transport.(*http.Transport)
	if client.Timeout != 5*time.Second || transport.Proxy != nil || transport.MaxResponseHeaderBytes != 16<<10 {
		t.Fatal("source request limits changed")
	}
	client.Timeout = 100 * time.Millisecond
	if viewer(t.Context(), newServer(sample, mux), "/api/bridge").Code != 502 {
		t.Fatal("expected gateway error after timeout")
	}
}

func TestBridgeJobOutcomes(t *testing.T) {
	for _, tc := range []struct {
		protocol, stage, outcome, reason, detail string
		ok                                       bool
	}{
		{"torrent", "staged", "imported", "none", "", true},
		{"usenet", "staged", "partial", "none", "", true},
		{"usenet", "staged", "private", "none", "", false},
		{"usenet", "on_hold", "unknown", "temporary", "", true},
		{"torrent", "on_hold", "unknown", "temporary", "", false},
		{"torrent", "in_progress", "unknown", "none", "", true},
		{"torrent", "unknown", "unknown", "unknown", "", true},
		{"usenet", "failed", "unknown", "rejected", "article_missing", true},
		{"usenet", "failed", "unknown", "rejected", "nzb_no_supported_video.samples_only", true},
		{"usenet", "failed", "unknown", "rejected", "nzb_no_supported_video.checksum", false},
		{"usenet", "failed", "unknown", "unknown", "article_missing", false},
	} {
		job := map[string]string{"app": "radarr", "protocol": tc.protocol, "stage": tc.stage, "outcome": tc.outcome, "reason": tc.reason, "detail": tc.detail}
		if validJob(job) != tc.ok {
			t.Errorf("unexpected result for %q and %q", tc.stage, tc.reason)
		}
	}
}

func TestStalledTLSSocketClosesAfterViewerCancels(t *testing.T) {
	resetSources(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline := time.Now().Add(4 * time.Second)
	if err := listener.(*net.TCPListener).SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	configure(t, "CORE", "https://"+listener.Addr().String(), "fl_"+strings.Repeat("a", 43))
	mux := routes()
	if err := registerSources(mux, sample); err != nil {
		t.Fatal(err)
	}
	handler, _ := mux.Handler(httptest.NewRequest("GET", "/api/core", nil))
	transport := handler.(*source).client.Transport.(*http.Transport)
	if transport.DialContext == nil || transport.MaxConnsPerHost != 4 ||
		transport.TLSHandshakeTimeout <= 0 || transport.TLSHandshakeTimeout > 3*time.Second {
		t.Error("transport must bound dial, handshake and connection count")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- viewer(ctx, newServer(sample, mux), "/api/core").Code }()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	// Consume the first byte of ClientHello, then leave the handshake stalled.
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case code := <-done:
		if code != 502 {
			t.Fatalf("status %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not release viewer")
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("waiting for transport to close the stalled TLS socket: %v", err)
	}
}

func TestCorePlaybackTitles(t *testing.T) {
	for _, title := range []string{"L’été S01E05", "Director's cut", "Film (2026)"} {
		if safeTitle(title, nil) != title {
			t.Errorf("valid title hidden: %q", title)
		}
	}
	for _, marker := range []string{"Passkey", "secret", "API key", "api-key", "TMDB", "IMDb", "TVDB", "tt1234567", "10-12-34-56"} {
		if safeTitle("Film "+marker, nil) != "Hidden title" {
			t.Errorf("private marker accepted: %q", marker)
		}
	}
}
