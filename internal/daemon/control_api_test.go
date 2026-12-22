package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"flodni/internal/apiauth"
	"flodni/internal/flog"
)

// controlAPIServer serves the real /api/config and /api/restart handlers behind the
// real bearer middleware, with the control token fixed at start-up the way main fixes
// it, over a config.json holding fileToken. restarts counts the stubbed restart.
func controlAPIServer(t *testing.T, startToken, fileToken string) (h http.Handler, cfgPath string, restarts *int) {
	t.Helper()
	cfgPath = filepath.Join(t.TempDir(), "config.json")
	body := `{"log_level":"info"}`
	if fileToken != "" {
		body = `{"log_level":"info","api_token":"` + fileToken + `"}`
	}
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MKV_PROXY_CONFIG_PATH", cfgPath)
	t.Setenv("FLODNI_API_TOKEN", "")

	newTestApp(t).controlToken = startToken
	prevCfg, prevLog, prevRestart := globalConfig.Load(), logger, restartSelf
	cfg := loadCfg(t)
	globalConfig.Store(&cfg)
	logger = flog.NewText(io.Discard)
	n := 0
	restarts = &n
	restartSelf = func() { n++ }
	t.Cleanup(func() {
		globalConfig.Store(prevCfg)
		logger, restartSelf = prevLog, prevRestart
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/api/config", handleConfig)
	mux.HandleFunc("/api/restart", handleRestart)
	return apiauth.Middleware(app.controlToken, nil, mux), cfgPath, restarts
}

func doControl(h http.Handler, path, body, bearer string) (int, string) {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func fileToken(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		APIToken string `json:"api_token"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	return c.APIToken
}

func TestOpenPortRefusesSettingToken(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	before, _ := os.ReadFile(path)
	for _, body := range []string{
		`{"log_level":"debug","api_token":"attacker"}`,
		`{"api_token":"attacker"}`,
	} {
		code, resp := doControl(h, "/api/config", body, "")
		if code != http.StatusForbidden {
			t.Fatalf("open port, token in body %s: status %d, want 403", body, code)
		}
		if !strings.Contains(resp, "FLODNI_API_TOKEN") || !strings.Contains(resp, "config.json") || !json.Valid([]byte(resp)) {
			t.Fatalf("refusal must be JSON naming FLODNI_API_TOKEN and config.json, got %q", resp)
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("file changed on refusal:\n%s\n->\n%s", before, after)
	}
	if got := gc().ResolveAPIToken(""); got != "" {
		t.Fatalf("in-memory token changed: %q", got)
	}
}

func TestOpenPortAcceptsSaveWithoutNewToken(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	for _, body := range []string{
		`{"log_level":"debug"}`,                // absent
		`{"log_level":"debug","api_token":""}`, // echoes the empty value
	} {
		if code, resp := doControl(h, "/api/config", body, ""); code != http.StatusOK {
			t.Fatalf("open port save %s: status %d (%s), want 200", body, code, resp)
		}
	}
	if tok := fileToken(t, path); tok != "" {
		t.Fatalf("token written by an open save: %q", tok)
	}
}

func TestOpenPortRefusesRestart(t *testing.T) {
	h, _, restarts := controlAPIServer(t, "", "")
	code, resp := doControl(h, "/api/restart", "", "")
	if code != http.StatusForbidden {
		t.Fatalf("open port restart: status %d, want 403", code)
	}
	if !json.Valid([]byte(resp)) || !strings.Contains(resp, "FLODNI_API_TOKEN") {
		t.Fatalf("refusal must be JSON naming FLODNI_API_TOKEN, got %q", resp)
	}
	if *restarts != 0 {
		t.Fatal("restart action ran on a refused request")
	}
}

func TestTokenModeAuthenticatedTokenChange(t *testing.T) {
	h, path, _ := controlAPIServer(t, "old-token", "old-token")
	if code, _ := doControl(h, "/api/config", `{"api_token":"new-token"}`, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated change: status %d, want 401", code)
	}
	if code, resp := doControl(h, "/api/config", `{"api_token":"new-token"}`, "old-token"); code != http.StatusOK {
		t.Fatalf("authenticated change: status %d (%s), want 200", code, resp)
	}
	if tok := fileToken(t, path); tok != "new-token" {
		t.Fatalf("file token = %q, want new-token", tok)
	}
}

func TestTokenModeAuthenticatedRestart(t *testing.T) {
	h, _, restarts := controlAPIServer(t, "tok", "tok")
	if code, _ := doControl(h, "/api/restart", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated restart: status %d, want 401", code)
	}
	if *restarts != 0 {
		t.Fatal("restart ran without a token")
	}
	if code, _ := doControl(h, "/api/restart", "", "tok"); code != http.StatusOK {
		t.Fatalf("authenticated restart: status %d, want 200", code)
	}
	if *restarts != 1 {
		t.Fatalf("restart action ran %d times, want 1", *restarts)
	}
}

// The 403 tells the owner to edit config.json and restart. Until that restart the
// memory holds the start-up token (""), so a check against memory would let any open
// save write "" over the hand edit and keep the port open. The save keeps the file's.
func TestOpenPortSaveKeepsAHandEditedToken(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","api_token":"owner-edit"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, resp := doControl(h, "/api/config", `{"log_level":"debug"}`, ""); code != http.StatusOK {
		t.Fatalf("open save after a hand edit: status %d (%s), want 200", code, resp)
	}
	if tok := fileToken(t, path); tok != "owner-edit" {
		t.Fatalf("open save replaced the hand-edited token with %q", tok)
	}
	// Any posted token is refused, the pending one included: 200 for a match and 403
	// otherwise would answer guesses about it.
	if code, _ := doControl(h, "/api/config", `{"api_token":"owner-edit"}`, ""); code != http.StatusForbidden {
		t.Fatalf("open save naming the pending token: status %d, want 403", code)
	}
}

func TestOpenPortRefusalChecksTheDecodedTokenAndLeavesLiveConfig(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	before, _ := os.ReadFile(path)
	level := gc().LogLevel
	for _, body := range []string{
		`{"API_TOKEN":"attacker"}`,                     // encoding/json matches keys case-insensitively
		`{"api_token":"","api_token":"attacker"}`,      // the last duplicate wins
		`{"log_level":"debug","Api_Token":"attacker"}`, // a refused save changes nothing live
	} {
		if code, _ := doControl(h, "/api/config", body, ""); code != http.StatusForbidden {
			t.Fatalf("open port %s: status %d, want 403", body, code)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("file changed on refusal: %s", after)
	}
	if gc().LogLevel != level {
		t.Fatalf("live log_level changed on a refused save: %q -> %q", level, gc().LogLevel)
	}
}

// A file the daemon cannot parse (an owner mid-edit) would be replaced by defaults,
// dropping a token typed into it. With no token enforced, the save is refused.
func TestOpenPortRefusesSaveOverAnUnparsableFile(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	broken := []byte(`{"log_level":"info","api_token":"owner-edit",`)
	if err := os.WriteFile(path, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	code, resp := doControl(h, "/api/config", `{"log_level":"debug"}`, "")
	if code != http.StatusConflict || !json.Valid([]byte(resp)) {
		t.Fatalf("open save over an unparsable file: status %d (%q), want 409 with a JSON error", code, resp)
	}
	if after, _ := os.ReadFile(path); string(after) != string(broken) {
		t.Fatalf("unparsable file overwritten: %s", after)
	}
}

// allowed_hosts is like api_token: on an open port any client could widen or clear
// the list the next start enforces, so a changed value is refused. The file is read
// fresh, so a hand edit is compared, not the start-up value.
func TestOpenPortRefusesChangingAllowedHosts(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","allowed_hosts":["x.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadCfg(t) // the running config holds the list too
	globalConfig.Store(&cfg)
	before, _ := os.ReadFile(path)
	for _, body := range []string{
		`{"allowed_hosts":["evil.example"]}`,
		`{"allowed_hosts":["x.example","evil.example"]}`,
		`{"allowed_hosts":[]}`,
		`{"log_level":"debug","allowed_hosts":["evil.example"]}`,
	} {
		code, resp := doControl(h, "/api/config", body, "")
		if code != http.StatusForbidden || !json.Valid([]byte(resp)) || !strings.Contains(resp, "allowed_hosts") {
			t.Fatalf("open port, %s: status %d body %q, want 403 JSON naming allowed_hosts", body, code, resp)
		}
	}
	if after, _ := os.ReadFile(path); string(before) != string(after) {
		t.Fatalf("file changed on refusal:\n%s\n->\n%s", before, after)
	}
}

func TestOpenPortAcceptsSameOrAbsentAllowedHosts(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","allowed_hosts":["x.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"log_level":"debug"}`,
		`{"log_level":"debug","allowed_hosts":["x.example"]}`,
		`{"log_level":"debug","allowed_hosts":["X.Example:9080"]}`,
	} {
		if code, resp := doControl(h, "/api/config", body, ""); code != http.StatusOK {
			t.Fatalf("open port save %s: status %d (%s), want 200", body, code, resp)
		}
		data, _ := os.ReadFile(path)
		var c struct {
			AllowedHosts []string `json:"allowed_hosts"`
		}
		if err := json.Unmarshal(data, &c); err != nil || len(c.AllowedHosts) != 1 || c.AllowedHosts[0] != "x.example" {
			t.Fatalf("after %s the file holds %s, want allowed_hosts [x.example]", body, data)
		}
	}
}

func TestTokenModeAllowsChangingAllowedHosts(t *testing.T) {
	h, path, _ := controlAPIServer(t, "tok", "tok")
	if code, resp := doControl(h, "/api/config", `{"allowed_hosts":["new.example"]}`, "tok"); code != http.StatusOK {
		t.Fatalf("authenticated change: status %d (%s), want 200", code, resp)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"new.example"`) {
		t.Fatalf("change not written: %s", data)
	}
}

// gostorm_url feeds the engine allowlist, so on an open port a changed host there is
// a changed list: the derived value is gated, not each field.
func TestOpenPortRefusesGostormURLThatWidensTheList(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"gostorm_url":"http://127.0.0.1:8090","allowed_hosts":["x.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	code, resp := doControl(h, "/api/config", `{"gostorm_url":"http://attacker.example:8090","allowed_hosts":["x.example"]}`, "")
	if code != http.StatusForbidden || !json.Valid([]byte(resp)) {
		t.Fatalf("changed gostorm_url host: status %d body %q, want 403 JSON", code, resp)
	}
	if after, _ := os.ReadFile(path); string(before) != string(after) {
		t.Fatalf("file changed on refusal:\n%s\n->\n%s", before, after)
	}
	for _, u := range []string{"http://127.0.0.1:9999", "http://10.0.0.5:8090", "http://localhost:8090", "http://127.0.0.1:8090"} {
		body := `{"log_level":"debug","gostorm_url":"` + u + `","allowed_hosts":["x.example"]}`
		if code, resp := doControl(h, "/api/config", body, ""); code != http.StatusOK {
			t.Fatalf("gostorm_url %s leaves the effective set unchanged: status %d (%s), want 200", u, code, resp)
		}
	}
}

// A post equal to the running list is unchanged, so a panel save does not 403 and does
// not overwrite a hand edit that has not been restarted into effect.
func TestOpenPortSaveEqualToRunningListKeepsTheHandEdit(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"allowed_hosts":["old.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadCfg(t) // the running config: old.example
	globalConfig.Store(&cfg)
	if err := os.WriteFile(path, []byte(`{"allowed_hosts":["old.example","hand.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, resp := doControl(h, "/api/config", `{"log_level":"debug","allowed_hosts":["old.example"]}`, ""); code != http.StatusOK {
		t.Fatalf("save equal to the running list: status %d (%s), want 200", code, resp)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "hand.example") {
		t.Fatalf("hand edit lost: %s", data)
	}
}

func TestInvalidPostedAllowedHostsIs400(t *testing.T) {
	for _, tok := range []string{"", "tok"} {
		h, path, _ := controlAPIServer(t, tok, tok)
		before, _ := os.ReadFile(path)
		for _, body := range []string{`{"allowed_hosts":["https://x.example"]}`, `{"allowed_hosts":["ok.example","*.example"]}`, `{"allowed_hosts":[".example.com"]}`} {
			if code, _ := doControl(h, "/api/config", body, tok); code != http.StatusBadRequest {
				t.Fatalf("token %q, %s: status %d, want 400", tok, body, code)
			}
		}
		if after, _ := os.ReadFile(path); string(before) != string(after) {
			t.Fatalf("file changed on a 400:\n%s\n->\n%s", before, after)
		}
	}
}

// A type error in another key makes the file fail to load. Since ADR 0004 a save
// over it is refused (409) in every mode, so the list it holds is never overwritten
// and the file is left as the owner wrote it.
func TestSaveOverATypeErrorFileIs409AndLeavesTheList(t *testing.T) {
	h, path, _ := controlAPIServer(t, "tok", "tok")
	broken := `{"api_token":"tok","allowed_hosts":["x.example"],"metrics_port":"abc"}`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, resp := doControl(h, "/api/config", `{"log_level":"debug"}`, "tok"); code != http.StatusConflict {
		t.Fatalf("save: status %d (%s), want 409", code, resp)
	}
	if data, _ := os.ReadFile(path); string(data) != broken {
		t.Fatalf("the save changed the file: %s", data)
	}
}

func fileAuthTokensFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		V string `json:"auth_tokens_file"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	return c.V
}

// auth_tokens_file is startup-only in every mode: a posted value that differs from the
// file's is refused with a JSON 403 and nothing is written.
func TestAuthTokensFileIsStartupOnly(t *testing.T) {
	for _, mode := range []struct{ name, startTok, fileTok, bearer string }{
		{"open port", "", "", ""},
		{"token mode", "tok", "tok", "tok"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h, path, _ := controlAPIServer(t, mode.startTok, mode.fileTok)
			before, _ := os.ReadFile(path)
			code, resp := doControl(h, "/api/config", `{"log_level":"debug","auth_tokens_file":"/attacker/tokens.json"}`, mode.bearer)
			if code != http.StatusForbidden {
				t.Fatalf("status %d (%s), want 403", code, resp)
			}
			if !json.Valid([]byte(resp)) || !strings.Contains(resp, "auth_tokens_file is startup-only") {
				t.Fatalf("refusal must be JSON saying startup-only, got %q", resp)
			}
			after, _ := os.ReadFile(path)
			if string(before) != string(after) {
				t.Fatalf("file changed on refusal:\n%s\n->\n%s", before, after)
			}
		})
	}
}

// With the path supplied by the environment only, a panel save (which posts back what
// GET returned, the environment's path included) never writes it to the file.
func TestSaveNeverPersistsTheEnvironmentsTokensFile(t *testing.T) {
	t.Setenv("FLODNI_AUTH_TOKENS_FILE", "/run/secrets/tokens.json")
	h, path, _ := controlAPIServer(t, "", "")
	for _, body := range []string{
		`{"log_level":"debug"}`,
		`{"log_level":"debug","auth_tokens_file":"/run/secrets/tokens.json"}`,
		`{"log_level":"debug","auth_tokens_file":""}`,
	} {
		if code, resp := doControl(h, "/api/config", body, ""); code != http.StatusOK {
			t.Fatalf("%s: status %d (%s), want 200", body, code, resp)
		}
		if got := fileAuthTokensFile(t, path); got != "" {
			t.Fatalf("%s: the environment's path was written to config.json: %q", body, got)
		}
	}
}

// A post that omits the key (or echoes the file's value) keeps what the file holds.
func TestSaveKeepsTheFilesTokensFile(t *testing.T) {
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","auth_tokens_file":"/etc/flodni/tokens.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"log_level":"debug"}`,
		`{"log_level":"debug","auth_tokens_file":"/etc/flodni/tokens.json"}`,
		`{"log_level":"debug","auth_tokens_file":""}`,
	} {
		if code, resp := doControl(h, "/api/config", body, ""); code != http.StatusOK {
			t.Fatalf("%s: status %d (%s), want 200", body, code, resp)
		}
		if got := fileAuthTokensFile(t, path); got != "/etc/flodni/tokens.json" {
			t.Fatalf("%s: the file's value became %q", body, got)
		}
	}
}

// The env path differs from the file's: echoing the running (env) path or the file's own
// saves, anything else is refused, and the file keeps its own value throughout.
func TestStartupOnlyWithEnvAndFileOnDifferentPaths(t *testing.T) {
	t.Setenv("FLODNI_AUTH_TOKENS_FILE", "/run/secrets/env.json")
	h, path, _ := controlAPIServer(t, "", "")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","auth_tokens_file":"/etc/flodni/file.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/run/secrets/env.json", "/etc/flodni/file.json"} {
		if code, resp := doControl(h, "/api/config", `{"auth_tokens_file":"`+p+`"}`, ""); code != http.StatusOK {
			t.Fatalf("%s: %d %s", p, code, resp)
		}
		if got := fileAuthTokensFile(t, path); got != "/etc/flodni/file.json" {
			t.Fatalf("after %s the file holds %q", p, got)
		}
	}
	if code, _ := doControl(h, "/api/config", `{"auth_tokens_file":"/other.json"}`, ""); code != http.StatusForbidden {
		t.Fatalf("a third path: %d, want 403", code)
	}
	if got := fileAuthTokensFile(t, path); got != "/etc/flodni/file.json" {
		t.Fatalf("file holds %q", got)
	}
}

// A deployment whose file names a tokens file (scoped on the next start) refuses a
// posted path too, whatever the control token is.
func TestStartupOnlyWhenTheFileNamesATokensFile(t *testing.T) {
	h, path, _ := controlAPIServer(t, "tok", "tok")
	if err := os.WriteFile(path, []byte(`{"log_level":"info","api_token":"tok","auth_tokens_file":"/etc/flodni/file.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if code, _ := doControl(h, "/api/config", `{"auth_tokens_file":"/attacker.json"}`, "tok"); code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", code)
	}
	if code, _ := doControl(h, "/api/config", `{"log_level":"info"}`, "tok"); code != http.StatusOK {
		t.Fatalf("an unrelated save: %d", code)
	}
	if got := fileAuthTokensFile(t, path); got != "/etc/flodni/file.json" {
		t.Fatalf("file holds %q (was %s)", got, before)
	}
}

func TestCatchupEvictionSettingPersistsAndAppliesLive(t *testing.T) {
	h, _, _ := controlAPIServer(t, "", "")
	deps := addWarmerDeps(&fileStateIndex{}, nil)
	if deps.CatchupEvictNeverPlayed() {
		t.Fatal("catch-up eviction must default off")
	}

	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"warm_catchup_evict_never_played":true}`, true},
		{`{"log_level":"info"}`, true},
		{`{"warm_catchup_evict_never_played":false}`, false},
	} {
		if code, body := doControl(h, "/api/config", tc.body, ""); code != http.StatusOK {
			t.Fatalf("POST %s: status %d (%s)", tc.body, code, body)
		}
		code, body := getConfig(h, "")
		var got struct {
			Evict *bool `json:"warm_catchup_evict_never_played"`
		}
		if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || got.Evict == nil || *got.Evict != tc.want {
			t.Fatalf("GET after POST %s: status %d (%s)", tc.body, code, body)
		}
		if deps.CatchupEvictNeverPlayed() != tc.want {
			t.Fatalf("existing warmer dependencies must see live setting %v", tc.want)
		}
		if got := loadCfg(t).WarmCatchupEvictNeverPlayed; got != tc.want {
			t.Fatalf("setting loaded back from disk = %v, want %v", got, tc.want)
		}
	}
}

func TestPieceCacheBudgetIsStartupOnly(t *testing.T) {
	const running = `"piece_cache_budget_mib":128`
	s := newScopedFixture(t, ","+running)
	original := readCfgFile(t, s.cfgPath)
	if code, _ := s.do(http.MethodPost, "/api/config", s.fx.Token["admin"], `{"piece_cache_budget_mib":0}`); code != http.StatusForbidden {
		t.Fatalf("service change returned %d, want 403", code)
	}
	post := func(body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, dashboardAdminConfig, strings.NewReader(body))
		req.Pattern = dashboardAdminConfig
		rec := httptest.NewRecorder()
		handleConfig(rec, req)
		if rec.Code != want {
			t.Fatalf("Dashboard POST %s: status %d, want %d", body, rec.Code, want)
		}
		if got := gc().PieceCacheBudgetMiB; got != 128 {
			t.Fatalf("Dashboard POST %s changed running budget to %d", body, got)
		}
	}
	for _, v := range []string{"0", "256", "-1", "8796093022208"} {
		post(`{"metrics_port":9080,"piece_cache_budget_mib":`+v+"}", http.StatusBadRequest)
		if readCfgFile(t, s.cfgPath) != original {
			t.Fatal("refusal changed the file")
		}
	}
	edit := func(v string) string {
		t.Helper()
		updated := strings.Replace(original, running, `"piece_cache_budget_mib":`+v, 1)
		if err := os.WriteFile(s.cfgPath, []byte(updated), 0600); err != nil {
			t.Fatal(err)
		}
		return updated
	}
	edit("256")
	for _, body := range []string{
		`{"metrics_port":9080}`,
		`{"metrics_port":9080,"piece_cache_budget_mib":128}`,
		`{"metrics_port":9080,"piece_cache_budget_mib":256}`,
	} {
		post(body, http.StatusOK)
		if got := loadCfg(t).PieceCacheBudgetMiB; got != 256 {
			t.Fatalf("Dashboard POST %s lost pending budget, got %d", body, got)
		}
	}
	invalid := edit("-1")
	post(`{"metrics_port":9080}`, http.StatusConflict)
	if readCfgFile(t, s.cfgPath) != invalid {
		t.Fatal("save overwrote an invalid pending edit")
	}
}

func TestDynamicCacheQuotaIsStartupOnly(t *testing.T) {
	const route = "/api/config"
	for _, enabled := range []bool{false, true} {
		value := strconv.FormatBool(enabled)
		t.Run(value, func(t *testing.T) {
			setting := `"dynamic_cache_quota":` + value
			change := `"dynamic_cache_quota":` + strconv.FormatBool(!enabled)
			s := newScopedFixture(t, ","+setting)
			post := func(body string, want int) {
				t.Helper()
				if code, _ := s.do(http.MethodPost, route, s.fx.Token["admin"], body); code != want {
					t.Fatalf("POST %s returned %d, want %d", body, code, want)
				}
			}
			post("{"+change+"}", http.StatusForbidden)
			edit := strings.Replace(readCfgFile(t, s.cfgPath), setting, change, 1)
			if err := os.WriteFile(s.cfgPath, []byte(edit), 0600); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{"{}", "{" + setting + "}", "{" + change + "}"} {
				post(body, http.StatusOK)
				if loadCfg(t).DynamicCacheQuota == enabled || gc().DynamicCacheQuota != enabled {
					t.Fatalf("POST %s lost a pending edit or changed the running quota policy", body)
				}
			}
		})
	}
}

func TestConfirmedPlayingSessionsCountsOnlyLiveConfirmedSessions(t *testing.T) {
	reg := func(path string, ps *PlaybackState, handle bool) {
		ps.Path = path
		app.playbackRegistry.Store(path, ps)
		var h *MkvHandle
		if handle {
			h = &MkvHandle{path: path}
			app.activeHandles.Store(h, true)
		}
		t.Cleanup(func() {
			app.playbackRegistry.Delete(path)
			if h != nil {
				app.activeHandles.Delete(h)
			}
		})
	}
	base := confirmedPlayingSessions()
	reg("/m/live.mkv", &PlaybackState{IsHealthy: true}, true)
	reg("/m/live2.mkv", &PlaybackState{IsHealthy: true}, true)
	reg("/m/stopped.mkv", &PlaybackState{IsHealthy: true, IsStopped: true}, true)
	reg("/m/nohandle.mkv", &PlaybackState{IsHealthy: true}, false)
	reg("/m/unconfirmed.mkv", &PlaybackState{}, true)
	if got := confirmedPlayingSessions() - base; got != 2 {
		t.Errorf("counted %d, want 2 (live confirmed only)", got)
	}
}

func TestVerifyCacheBlocksIsStartupOnly(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			setting := `,"verify_cache_blocks":` + strconv.FormatBool(enabled)
			change := `,"verify_cache_blocks":` + strconv.FormatBool(!enabled)
			running := setting + `,"warmup_dir":"cache","warmup_head_size_mb":32,"warmup_tail_size_mb":8`
			pending := change + `,"warmup_dir":"next","warmup_head_size_mb":64,"warmup_tail_size_mb":16`
			s := newScopedFixture(t, running)
			original := readCfgFile(t, s.cfgPath)
			post := func(route, fields string, want int) {
				t.Helper()
				body := `{"metrics_port":9080` + fields + "}"
				var code int
				if route == dashboardAdminConfig {
					req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
					req.Pattern = route
					rec := httptest.NewRecorder()
					handleConfig(rec, req)
					code = rec.Code
				} else {
					code, _ = s.do(http.MethodPost, route, s.fx.Token["admin"], body)
				}
				if code != want {
					t.Fatalf("POST %s %s: got %d, want %d", route, fields, code, want)
				}
				if c := gc(); c.VerifyCacheBlocks != enabled || c.WarmupDir != "cache" || c.WarmupHeadSizeMB != 32 || c.WarmupTailSizeMB != 8 {
					t.Fatal("save changed running verification or index settings")
				}
			}
			post("/api/config", change, http.StatusForbidden)
			post(dashboardAdminConfig, change, http.StatusBadRequest)
			post(dashboardAdminConfig, `,"verify_cache_blocks":null`, http.StatusBadRequest)
			if readCfgFile(t, s.cfgPath) != original {
				t.Fatal("refusal changed the file")
			}
			edit := strings.Replace(original, running, pending, 1)
			if err := os.WriteFile(s.cfgPath, []byte(edit), 0600); err != nil {
				t.Fatal(err)
			}
			for _, route := range []string{"/api/config", dashboardAdminConfig} {
				for _, fields := range []string{"", running, pending} {
					post(route, fields, http.StatusOK)
					c := loadCfg(t)
					if c.VerifyCacheBlocks == enabled || c.WarmupDir != "next" || c.WarmupHeadSizeMB != 64 || c.WarmupTailSizeMB != 16 {
						t.Fatalf("POST %s %s lost pending index settings", route, fields)
					}
				}
			}
			post(dashboardAdminConfig, `,"warmup_head_size_mb":48,"warm_on_add":true`, http.StatusOK)
			if c := loadCfg(t); c.WarmupHeadSizeMB != 48 || !c.WarmOnAdd || !gc().WarmOnAdd {
				t.Fatal("valid edits must still save and unrelated live settings must still apply")
			}
			if !enabled {
				post(dashboardAdminConfig, `,"warmup_tail_size_mb":4097`, http.StatusBadRequest)
				if loadCfg(t).WarmupTailSizeMB != 16 {
					t.Fatal("invalid edit reached disk")
				}
			}
		})
	}
}
