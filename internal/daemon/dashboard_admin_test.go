package daemon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/config"
	sets "flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
)

// Sign short-lived assertions against an ephemeral local issuer. Exercise the
// actual startup verifier, including its allowlist and signature checks.
func adminIssuer(t *testing.T) (config.AuthJWT, func(string) string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	pub := key.PublicKey
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"keys":[{"kid":"test","kty":"EC","crv":"P-256","x":"%s","y":"%s"}]}`,
			enc(pub.X.FillBytes(make([]byte, 32))), enc(pub.Y.FillBytes(make([]byte, 32))))
	}))
	t.Cleanup(server.Close)
	prev := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prev })
	cfg := config.AuthJWT{Issuer: server.URL, Audience: "test", JWKSURL: server.URL, Header: "X-Test-Assertion",
		AllowedEmails: []string{"admin@example.test"}}
	return cfg, func(email string) string {
		claims := fmt.Sprintf(`{"iss":%q,"aud":"test","sub":"synthetic","email":%q,"exp":%d}`, server.URL, email, time.Now().Add(time.Hour).Unix())
		input := enc([]byte(`{"alg":"ES256","kid":"test"}`)) + "." + enc([]byte(claims))
		hash := sha256.Sum256([]byte(input))
		r, s, err := ecdsa.Sign(rand.Reader, key, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		return input + "." + enc(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
	}
}

func TestDashboardAdmin(t *testing.T) {
	cfg, mint := adminIssuer(t)
	secret := strings.Repeat("x", 26)
	block, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := newScopedFixture(t, `,"auth_jwt":`+string(block)+`,"plex":{"token":"`+secret+`"}`)
	// An admin bearer named "jwt" is still not a proxy assertion.
	entries := strings.Replace(readCfgFile(t, s.fx.Path), `"name":"admin"`, `"name":"jwt"`, 1)
	if err := os.WriteFile(s.fx.Path, []byte(entries), 0600); err != nil {
		t.Fatal(err)
	}
	tokens, err := startAuth(gc(), logger)
	if err != nil {
		t.Fatal(err)
	}
	app.auth = tokens
	verified, err := startJWT(gc())
	if err != nil {
		t.Fatal(err)
	}
	unlisted := cfg
	unlisted.AllowedEmails = nil
	unrestricted, err := startJWT(&config.Config{AuthJWT: &unlisted})
	if err != nil {
		t.Fatal(err)
	}
	routes := apiauth.NewRegistrar()
	restarts := 0
	h := fillStubs(controlHandlers{}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) })
	h.Config, h.Restart = handleConfig, handleRestart
	// The separate service endpoint returns the full GoStorm settings.
	h.GostormSettings = func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(sets.Snapshot())
	}
	restartSelf = func() {
		if !restartRequested.Load() {
			t.Error("old process still available at signal time")
		}
		restarts++
	}
	old, readOnly := sets.BTsets, sets.ReadOnly
	sets.BTsets, sets.ReadOnly = sets.DefaultBTSets(), false
	sets.BTsets.BlockListURL, sets.BTsets.SslKey, sets.BTsets.SslCert = secret, secret, secret
	torr.SetPlaybackProbe(func() int { return 2 })
	t.Cleanup(func() {
		sets.BTsets, sets.ReadOnly = old, readOnly
		torr.SetPlaybackProbe(func() int { return 0 })
	})
	registerControlRoutes(routes, h)
	gate := newControlGate(routes, tokens, verified, gc())
	noList := newControlGate(routes, tokens, unrestricted, gc())
	valid, other := mint("admin@example.test"), mint("other@example.test")
	do := func(g http.Handler, method, path, body, assertion string, want int, headers ...string) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/dashboard/admin/"+path, strings.NewReader(body))
		req.Host = "localhost:9080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://localhost:9080")
		if assertion != "" {
			req.Header.Set(cfg.Header, assertion)
		}
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
		for _, private := range []string{valid, other, secret, cfg.AllowedEmails[0], s.fx.Token["admin"]} {
			if strings.Contains(w.Body.String(), private) || strings.Contains(s.logs.String(), private) {
				t.Fatal("private value in response or logs")
			}
		}
		return w.Body.String()
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "access"}, {"GET", "config"}, {"POST", "config"}, {"POST", "engine"}, {"POST", "restart"},
	} {
		m, path := route.method, route.path
		do(gate, m, path, "{}", "", 401)
		do(gate, m, path, "{}", other, 401)
		do(noList, m, path, "{}", valid, 403)
		do(gate, m, path, "{}", valid, 403, "Authorization", "Bearer "+s.fx.Token["admin"])
		do(gate, m, path, "{}", "", 401, "Cookie", "flodni_session=stale")
		do(gate, m, path, "{}", valid, 403, "Sec-Fetch-Site", "cross-site")
		if m == "POST" {
			do(gate, m, path, "{}", valid, 403, "Origin", "https://localhost:9081")
			do(gate, m, path, "{}", valid, 403, "Content-Type", "text/plain")
		}
	}
	for _, legacy := range []string{"", strings.Repeat("z", 24)} {
		store, err := apiauth.Load(apiauth.LoadOptions{APIToken: legacy})
		if err != nil {
			t.Fatal(err)
		}
		do(newControlGate(routes, store, verified, gc()), "GET", "access", "", valid, 403)
	}
	do(gate, "POST", "access", "{}", valid, 405)
	do(gate, "GET", "restart", "", valid, 405)
	do(gate, "GET", "engine", "", valid, 405)
	do(gate, "PUT", "config", "{}", valid, 405)
	do(gate, "POST", "config", "null", valid, 400)
	do(gate, "POST", "config", strings.Repeat(" ", 1<<20)+"{}", valid, 413)
	for _, body := range []string{`{"action":"def"}`, `{"action":"get","Action":"def"}`, `{"action":"set"}{}`, `{}`} {
		do(gate, "POST", "engine", body, valid, 400)
	}
	if restarts != 0 {
		t.Fatal("refusal reached a mutating handler")
	}
	do(gate, "GET", "access", "", valid, 204)
	do(gate, "GET", "access", "", valid, 204, "Cookie", "flodni_session=stale")
	do(gate, "GET", "access", "", valid+".", 401)
	settings := do(gate, "GET", "config", "", valid, 200)
	if !json.Valid([]byte(settings)) || strings.Contains(settings, "auth_jwt") {
		t.Fatal("invalid or unredacted Dashboard configuration")
	}
	const header = "X-Flodni-Settings"
	if strings.Contains(settings, "effective_settings") {
		t.Fatal("legacy comparison")
	}
	do(gate, "GET", "config", "", other, 401, header, "compare")
	do(noList, "GET", "config", "", valid, 403, header, "compare")
	checkPort := func(saved int) {
		t.Helper()
		body := do(gate, "GET", "config", "", valid, 200, header, "compare")
		var raw struct {
			Comparison struct {
				Fields map[string]json.RawMessage `json:"fields"`
			} `json:"effective_settings"`
		}
		if json.Unmarshal([]byte(body), &raw) != nil {
			t.Fatal("bad comparison")
		}
		var port struct{ Saved, Running int }
		if json.Unmarshal(raw.Comparison.Fields["metrics_port"], &port) != nil || port.Saved != saved || port.Running != 9080 {
			t.Errorf("port %+v", port)
		}
	}
	checkPort(9080)
	before, running := readCfgFile(t, s.cfgPath), gc()
	for _, body := range []string{
		`{"metrics_port":9080,"gostorm_url":"http://engine.example:8090"}`,
		`{"metrics_port":9080,"auth_panel_https":true}`,
		`{"metrics_port":9080,"subtitle_plan_maintenance":true}`,
		`{}`, `{"metrics_port":null}`, `{"metrics_port":0}`, `{"metrics_port":-1}`, `{"metrics_port":65536}`,
	} {
		do(gate, "POST", "config", body, valid, 400)
		if gc() != running || readCfgFile(t, s.cfgPath) != before {
			t.Error("invalid Dashboard configuration changed live or saved settings")
		}
	}
	for _, port := range []int{1, 65535} {
		body := strings.Replace(settings, `"metrics_port":9080`, fmt.Sprintf(`"metrics_port":%d`, port), 1)
		do(gate, "POST", "config", body, valid, 200)
		checkPort(port)
		if gc().MetricsPort != port {
			t.Errorf("valid Dashboard metrics port %d not applied", port)
		}
	}
	do(gate, "POST", "config", settings, valid, 200)
	saved := loadCfg(t)
	if !saved.AuthJWT.Same(&cfg) || saved.Plex.Token != secret {
		t.Fatal("save lost protected settings")
	}
	engine := do(gate, "POST", "engine", `{"action":"get"}`, valid, 200)
	var fields map[string]any
	if json.Unmarshal([]byte(engine), &fields) != nil || len(fields) != 20 {
		t.Fatal("expected only the 20 editable engine fields")
	}
	for _, key := range strings.Fields("CacheSize ReaderReadAHead UseDisk TorrentsSavePath ConnectionsLimit DownloadRateLimit UploadRateLimit TorrentDisconnectTimeout PeersListenPort RetrackersMode EnableIPv6 DisableDHT DisablePEX DisableTCP DisableUTP DisableUpload ForceEncrypt ResponsiveMode AdaptiveShield EnableDebug") {
		if fields[key] == nil {
			t.Errorf("missing editable field %s", key)
		}
	}
	changed := strings.Replace(engine, `"EnableIPv6":true`, `"EnableIPv6":false`, 1)
	if changed == engine {
		t.Fatal("no engine change in fixture")
	}
	put := `{"action":"set","sets":` + changed + `}`
	for _, bad := range []string{
		`{"action":"set","sets":{}}`, `{"action":"get","force":true}`,
		strings.Replace(put, `"CacheSize"`, `"BlockListURL"`, 1),
		strings.Replace(put, `"EnableIPv6":false`, `"EnableIPv6":null`, 1),
		strings.Replace(put, `"EnableIPv6":false`, `"EnableIPv6":"false"`, 1),
		strings.Replace(put, `"EnableIPv6":false`, `"EnableIPv6":false,"EnableIPv6":false`, 1),
		strings.Replace(put, `"sets"`, `"force":null,"sets"`, 1),
		strings.Replace(put, `"sets"`, `"force":true,"force":false,"sets"`, 1),
	} {
		do(gate, "POST", "engine", bad, valid, 400)
	}
	// Invalid settings must be refused before the playback interruption check.
	fields["EnableIPv6"], fields["UseDisk"] = false, true
	for _, tc := range []struct {
		path   string
		status int
	}{{"", 400}, {" \t ", 400}, {"/cache", 409}} {
		fields["TorrentsSavePath"] = tc.path
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		do(gate, "POST", "engine", `{"action":"set","sets":`+string(data)+`}`, valid, tc.status)
	}
	for _, tc := range []struct{ port, status int }{{-1, 400}, {0, 409}, {65535, 409}, {65536, 400}} {
		body := strings.Replace(put, `"PeersListenPort":0`, fmt.Sprintf(`"PeersListenPort":%d`, tc.port), 1)
		do(gate, "POST", "engine", body, valid, tc.status)
	}
	conflict := do(gate, "POST", "engine", put, valid, 409)
	if !strings.Contains(conflict, `"sessions":2`) || !strings.Contains(conflict, `"fields":["EnableIPv6"]`) {
		t.Error("restart refusal missing affected fields or session count")
	}
	sets.ReadOnly = true
	do(gate, "POST", "engine", strings.Replace(put, `"sets"`, `"force":true,"sets"`, 1), valid, 503)
	if !sets.Snapshot().EnableIPv6 {
		t.Fatal("refusal changed settings")
	}
	// Engine conflicts and refused requests leave the current process ready.
	do(gate, "GET", "config", "", valid, 200)
	do(gate, "POST", "restart", "{}", valid, 200)
	do(gate, "GET", "config", "", valid, 503)
	do(gate, "GET", "access", "", valid, 503)
	if restarts != 1 {
		t.Fatal("authorized changes did not reach the existing handlers")
	}
}

// Dashboard must warn before applying any editable change that rebuilds
// the torrent client. Settings absent from the editor cannot change there.
func TestDashboardAdminEngineClientKeys(t *testing.T) {
	source, err := os.ReadFile("../../dashboard/web/settings.mjs")
	if err != nil {
		t.Fatal(err)
	}
	_, tail, found := strings.Cut(string(source), "const clientKeys = [")
	list, _, closed := strings.Cut(tail, "]")
	if !found || !closed {
		t.Fatal("missing Dashboard clientKeys list")
	}
	got := strings.FieldsFunc(list, func(r rune) bool { return strings.ContainsRune(" \t\n\r,'\"", r) })
	slices.Sort(got)
	editable := dashboardEngineFields(&sets.BTSets{})
	var want []string
	for _, key := range sets.ClientFields() {
		if _, ok := editable[key]; ok {
			want = append(want, key)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("Dashboard clientKeys = %v, want %v", got, want)
	}
}

func TestComparisonDoesNotDisplaceConfig(t *testing.T) {
	newScopedFixture(t, "")
	get := func(pattern string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, pattern, nil)
		req.Pattern = pattern
		req.Header.Set("X-Flodni-Settings", "compare")
		rec := httptest.NewRecorder()
		handleConfig(rec, req)
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
		return rec.Body.String()
	}
	if strings.Contains(get("/api/config"), "effective_settings") {
		t.Fatal("comparison on the service API")
	}
	cfg := *gc()
	cfg.PhysicalSourcePath = strings.Repeat("x", (1<<20)-len(get(dashboardAdminConfig))+10)
	globalConfig.Store(&cfg)
	body := get(dashboardAdminConfig)
	if len(body) > 1<<20 || !json.Valid([]byte(body)) || strings.Contains(body, "effective_settings") {
		t.Fatal("comparison displaced a loadable config")
	}
}
