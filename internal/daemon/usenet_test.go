package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
)

func TestUsenetProviderConnectionLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	for _, value := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "100", "null", "12.0", "12.5", "1.2e1", `"12"`, "true"} {
		t.Run(value, func(t *testing.T) {
			config := `{"address":"localhost:563","username":"fixture","password":"fixture","connections":` + value + "}"
			if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := loadUsenetProviderConfig(path)
			switch value {
			case "2", "3", "4", "5", "6", "7", "8", "12":
				if err != nil || strconv.Itoa(got.Connections) != value {
					t.Fatalf("connections = %d, err = %v, want %s", got.Connections, err, value)
				}
			default:
				if err == nil {
					t.Fatal("accepted invalid connection count")
				}
			}
		})
	}
}

func TestUsenetCatalogQuotaLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	for _, quota := range []int64{1, 536870913, 2 << 30} {
		config := `{"address":"localhost:563","username":"fixture","password":"fixture","catalog_quota_bytes":` + strconv.FormatInt(quota, 10) + "}"
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := loadUsenetProviderConfig(path)
		if err != nil || got.CatalogQuotaBytes != quota {
			t.Errorf("quota %d returned %d, %v", quota, got.CatalogQuotaBytes, err)
		}
	}
}

func TestUsenetStartup(t *testing.T) {
	t.Setenv(usenetArchiveKeyEnv, "")
	source, state := t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "provider.json")
	const valid = `{"address":"localhost:563","username":"fixture","password":"fixture"}`
	set := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	runtime, stop, err := startUsenet("", source, state, nil)
	if err != nil || runtime.status() != (usenetStatus{}) {
		t.Fatalf("disabled: runtime=%v err=%v", runtime, err)
	}
	stop()
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("disabled changed state: %v, %v", entries, err)
	}
	refuse := func(tokens *apiauth.Tokens) {
		t.Helper()
		_, closeFn, err := startUsenet(path, source, state, tokens)
		if err == nil {
			closeFn()
			t.Fatal("expected startup refusal")
		}
		if strings.Contains(err.Error(), "fixture") {
			t.Fatal("startup error leaked config")
		}
	}
	degrade := func() {
		t.Helper()
		result, closeFn, err := startUsenet(path, source, state, auth)
		if err != nil {
			t.Fatalf("disabled the whole daemon: %v", err)
		}
		defer closeFn()
		if status := result.status(); !status.Enabled || status.Ready || !status.Degraded || status.Reason != "provider_config_invalid" {
			t.Fatalf("startup status: %+v", status)
		}
	}
	degrade() // missing file
	for _, content := range []string{
		"{", valid + valid, `{"fixture":true}`, "{}", strings.Repeat(" ", 16<<10) + valid,
		strings.Replace(valid, "}", `,"connections":1}`, 1),
		strings.Replace(valid, "}", `,"connections":null}`, 1),
		strings.Replace(valid, "}", `,"catalog_quota_bytes":0}`, 1),
		strings.Replace(valid, "}", `,"catalog_quota_bytes":2147483649}`, 1),
	} {
		set(content)
		degrade()
	}
	set(valid)
	if _, _, err := startUsenet(path, filepath.Dir(path), state, auth); err == nil {
		t.Fatal("provider file under the mount source was accepted")
	}
	refuse(nil) // open control port
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	degrade()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	linkedState := t.TempDir()
	if err := os.Symlink(source, filepath.Join(linkedState, "usenet")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, filepath.Join(linkedState, "root")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(source, "STATE"),              // not yet created
		linkedState,                                 // final directory redirects to source
		filepath.Join(linkedState, "root", "STATE"), // ancestor redirects to source
	} {
		if _, _, err := startUsenet(path, source, dir, auth); err == nil {
			t.Fatalf("unsafe state directory accepted: %s", dir)
		}
	}
	if entries, err := os.ReadDir(source); err != nil || len(entries) != 0 {
		t.Fatalf("startup wrote into the source directory: %v, %v", entries, err)
	}
	state = filepath.Join(state, "STATE") // normal first run
	runtime, stop, err = startUsenet(path, source, state, auth)
	if err != nil || !runtime.status().Ready || runtime.status().Connections != usenet.DefaultProviderConnections {
		t.Fatalf("enabled: runtime=%v err=%v", runtime, err)
	}
	stop()
	if _, err := os.Stat(filepath.Join(state, "usenet")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(source, "usenet")); err != nil {
		t.Fatal(err)
	}
	refuse(auth)
}

func TestUsenetCatalogFailureAndStatus(t *testing.T) {
	t.Setenv(usenetArchiveKeyEnv, "")
	source, state := t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "provider.json")
	const config = `{"address":"127.0.0.1:1","username":"fixture","password":"fixture","connections":2,"catalog_quota_bytes":450}`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(state, "usenet")
	if err := os.WriteFile(catalog, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	auth, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	start := func() *usenetRuntime {
		t.Helper()
		u, stop, err := startUsenet(path, source, state, auth)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		return u
	}
	u := start()
	rec := httptest.NewRecorder()
	u.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/library/nzb/status", nil))
	var status usenetStatus
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(rec.Body.Bytes(), &status) != nil || strings.Contains(rec.Body.String(), "fixture") ||
		strings.Contains(rec.Body.String(), "127.0.0.1") {
		t.Fatalf("unsafe or unavailable status: %d %q", rec.Code, rec.Body.String())
	}
	if !status.Enabled || status.Ready || !status.Degraded || status.Reason != "catalog_unavailable" ||
		status.Connections != 2 || status.Catalog.LimitBytes != 450 {
		t.Fatalf("catalog status: %+v", status)
	}
	for _, handler := range []http.HandlerFunc{newNZBHandler(u), newNZBCheckHandler(u)} {
		rec = httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable catalog route returned %d", rec.Code)
		}
	}
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	status = start().status()
	// Startup is independent of the actual provider's reachability.
	if !status.Ready || status.Degraded || status.Connections != 2 || status.Catalog.LimitBytes != 450 ||
		!status.Catalog.UsageKnown {
		t.Fatalf("restored catalog status: %+v", status)
	}
}

type nzbFetch func(context.Context, string) (usenet.Article, error)

func (nzbFetch) CheckAvailable(ctx context.Context, _ []string) error {
	return ctx.Err()
}

func (*mountArticles) CheckAvailable(ctx context.Context, _ []string) error {
	return ctx.Err()
}

func (f nzbFetch) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	return f(ctx, id)
}

func TestUsenetUpload(t *testing.T) {
	const nzb = `<nzb><file subject="test.mkv"><segments><segment bytes="10" number="1">one@example.org</segment></segments></file></nzb>`
	call := func(h http.HandlerFunc, method, content string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/library/nzb", strings.NewReader(content))
		rec := httptest.NewRecorder()
		h(rec, req)
		if values := rec.Header().Values("X-Flodni-NZB-Failure"); len(values) != 0 && code != 502 && code != 504 {
			t.Fatalf("unexpected failure header for %d: %v", code, values)
		}
		if rec.Code != code || strings.Contains(rec.Body.String(), "one@example.org") {
			t.Fatalf("want %d and no message IDs, got %d %q", code, rec.Code, rec.Body.String())
		}
		return rec
	}
	call(newNZBHandler(nil), "POST", nzb, 404)
	var handler http.HandlerFunc
	var failure error
	lib, err := usenet.Open(t.TempDir(), nzbFetch(func(ctx context.Context, id string) (usenet.Article, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded fetch")
		}
		if failure != nil {
			return usenet.Article{}, failure
		}
		call(handler, "POST", nzb, 429)
		return usenet.Article{Data: []byte("\x1a\x45\xdf\xa3data"), Size: 8, Part: 1}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler = newNZBHandler(&usenetRuntime{enabled: true, library: lib})
	call(handler, "GET", nzb, 405)
	for _, tc := range []struct {
		body   string
		code   int
		text   string
		reason string
	}{
		{"https://example.org", 400, "invalid NZB\n", "nzb_invalid"},
		{strings.Replace(nzb, `number="1"`, `number="2"`, 1), 400, "invalid NZB\n", "nzb_segment_gap"},
		{strings.Repeat("x", usenet.MaxNZBBytes+1), 413, "NZB too large\n", "nzb_too_large"},
		{strings.Replace(nzb, ".mkv", ".rar", 1), 422, "unsupported NZB\n", "nzb_archive_volumes"},
	} {
		rec := call(handler, "POST", tc.body, tc.code)
		if got := rec.Header().Get(nzbReasonHeader); got != tc.reason || rec.Body.String() != tc.text || rec.Header().Get("X-Flodni-NZB-Detail") != "" {
			t.Fatalf("got header %q and body %q, want %q and %q", got, rec.Body.String(), tc.reason, tc.text)
		}
	}
	const archive = `<nzb>
	<file subject="test.rar"><segments><segment number="1">one@example.org</segment></segments></file>
	<file subject="test.r00"><segments><segment number="1">two@example.org</segment></segments></file>
	</nzb>`
	for _, tc := range []struct {
		body, reason, detail string
	}{
		{strings.Replace(nzb, ".mkv", ".nfo", 1), "nzb_no_supported_video", "sidecars_only"},
		{archive, "archive_header", "signature"},
	} {
		rec := call(handler, "POST", tc.body, 422)
		if rec.Header().Get(nzbReasonHeader) != tc.reason || rec.Header().Get("X-Flodni-NZB-Detail") != tc.detail ||
			rec.Body.String() != "unsupported NZB\n" {
			t.Fatalf("unexpected NZB rejection: %v %q", rec.Header(), rec.Body.String())
		}
	}
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{errors.New("provider_timeout one@example.org"), 502, ""},
		{context.DeadlineExceeded, 504, ""},
		{usenet.ErrProviderTimeout, 502, "provider_timeout"},
		{usenet.ErrProviderOther, 502, "provider_other"},
		{errors.Join(usenet.ErrProviderTimeout, context.DeadlineExceeded), 504, "provider_timeout"},
		{errors.Join(usenet.ErrProviderOther, context.DeadlineExceeded), 504, "provider_other"},
	} {
		failure = tc.err
		rec := call(handler, "POST", nzb, tc.code)
		wantBody := "NZB import failed\n"
		if tc.code == 504 {
			wantBody = "NZB import timed out\n"
		}
		values := rec.Header().Values("X-Flodni-NZB-Failure")
		if len(values) > 1 || (len(values) == 1) != (tc.want != "") || rec.Header().Get("X-Flodni-NZB-Failure") != tc.want ||
			rec.Header().Get(nzbReasonHeader) != "" || rec.Body.String() != wantBody {
			t.Errorf("%d: headers %v, body %q, want failure %q", tc.code, rec.Header(), rec.Body.String(), tc.want)
		}
	}
	failure = errors.Join(usenet.ErrCatalogFull, usenet.ErrProviderOther)
	call(handler, "POST", nzb, 507)
	failure = errors.Join(usenet.ErrManifestConflict, usenet.ErrProviderTimeout)
	call(handler, "POST", nzb, 409)
	failure = errors.Join(usenet.ErrUnsupported, usenet.ErrProviderOther)
	call(handler, "POST", nzb, 422)
	failure = nil
	rec := call(handler, "POST", nzb, 201)
	var result struct {
		ID    string
		Files []struct {
			Path string
			Size int64
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if lib.Get(result.ID) == nil || len(result.Files) != 1 || result.Files[0].Path != "usenet/"+result.ID+"/test.mkv" || result.Files[0].Size != 8 {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
}

type nzbCheckSource struct {
	mountArticles
	check func(context.Context) error
}

func (s *nzbCheckSource) CheckAvailable(ctx context.Context, _ []string) error {
	if s.check != nil {
		return s.check(ctx)
	}
	return nil
}

func TestUsenetLookup(t *testing.T) {
	source := &nzbCheckSource{}
	dir := t.TempDir()
	lib, err := usenet.Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &usenetRuntime{enabled: true, library: lib}
	call := func(handler http.HandlerFunc, method, data string, want int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(method, "/api/library/nzb/lookup", strings.NewReader(data)))
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "example.invalid") {
			t.Fatalf("want %d without provider details, got %d %q", want, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	add := call(newNZBHandler(runtime), "POST", mountNZB, 201)
	var result struct{ ID string }
	if err := json.Unmarshal([]byte(add), &result); err != nil {
		t.Fatal(err)
	}
	source.check = func(context.Context) error {
		t.Fatal("lookup contacted the provider")
		return nil
	}
	before := source.calls
	body := `{"id":"` + result.ID + `"}`
	lookup := newNZBLookupHandler(runtime)
	if got := call(lookup, "POST", body, 200); got != add {
		t.Fatal("lookup does not match the admission response")
	}
	call(lookup, "GET", body, 405)
	for _, bad := range []string{"", "{}", body + "{}", body + strings.Repeat(" ", 1025-len(body)), body[:len(body)-1] + "," + body[1:], strings.ToUpper(body)} {
		call(lookup, "POST", bad, 400)
	}
	absent := call(lookup, "POST", `{"id":"`+strings.Repeat("a", 64)+`"}`, 404)
	if strings.TrimSpace(absent) != `{"status":"absent"}` || call(newNZBLookupHandler(nil), "POST", body, 404) == absent {
		t.Fatal("lookup confused disabled Usenet with local absence")
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	partial, err := usenet.Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	incomplete := newNZBLookupHandler(&usenetRuntime{enabled: true, library: partial})
	call(incomplete, "POST", body, 200)
	call(incomplete, "POST", `{"id":"`+strings.Repeat("a", 64)+`"}`, 503)
	if source.calls != before || len(lib.List()) != 1 {
		t.Fatal("lookup fetched an article or changed the catalog")
	}
}

func TestUsenetCheck(t *testing.T) {
	source := &nzbCheckSource{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	body := `{"id":"` + release.ID + `"}`
	check := newNZBCheckHandler(&usenetRuntime{enabled: true, library: lib})
	call := func(handler http.HandlerFunc, method, data string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(method, "/api/library/nzb/check", strings.NewReader(data)))
		if rec.Header().Get("X-Flodni-NZB-Failure") != "" {
			t.Fatal("recheck exposed an upload-only failure header")
		}
		if rec.Code != want || strings.Contains(rec.Body.String(), "example.invalid") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("want %d without provider details, got %d %q", want, rec.Code, rec.Body.String())
		}
		return rec
	}
	source.check = func(context.Context) error {
		t.Fatal("invalid request reached the provider")
		return nil
	}
	call(newNZBCheckHandler(nil), "POST", body, 404)
	call(check, "GET", body, 405)
	call(check, "POST", `{"id":"`+strings.Repeat("a", 64)+`"}`, 404)
	for _, data := range []string{
		"", "{", "null", `[]`, `{}`, `{"id":12}`, `{"id":"../path"}`,
		strings.Replace(body, "id", "ID", 1), `{"id":"` + strings.Repeat("A", 64) + `"}`,
		strings.Replace(body, release.ID, strings.Repeat("x", 64), 1),
		body + " {}", body + strings.Repeat(" ", 1025-len(body)),
		body[:len(body)-1] + "," + body[1:], `{"url":"https://example.invalid",` + body[1:],
	} {
		call(check, "POST", data, 400)
	}
	var failure error
	source.check = func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 120*time.Second {
			t.Fatal("unbounded recheck")
		}
		if rec := call(check, "POST", body, 429); rec.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry interval")
		}
		return failure
	}
	for _, tc := range []struct {
		err    error
		code   int
		status string
	}{
		{nil, 200, "available"},
		{usenet.ErrUnsupported, 200, "missing"},
		{errors.New("provider detail a@example.invalid"), 502, ""},
		{usenet.ErrProviderOther, 502, ""},
		{context.DeadlineExceeded, 504, ""},
	} {
		failure = tc.err
		rec := call(check, "POST", body, tc.code)
		if tc.status != "" && strings.TrimSpace(rec.Body.String()) != `{"status":"`+tc.status+`"}` {
			t.Fatalf("unexpected result %q", rec.Body.String())
		}
	}
	if source.calls != 2 || lib.Get(release.ID) != release {
		t.Fatal("recheck fetched article bodies or changed the catalog")
	}
	source.check = func(context.Context) error {
		source.check = nil // let the upload's own availability check succeed
		rec := httptest.NewRecorder()
		newNZBHandler(&usenetRuntime{enabled: true, library: lib})(rec, httptest.NewRequest("POST", "/api/library/nzb", strings.NewReader(mountNZB)))
		if rec.Code != http.StatusCreated {
			t.Errorf("recheck blocked upload: %d", rec.Code)
		}
		return nil
	}
	call(check, "POST", body+strings.Repeat(" ", 1024-len(body)), 200)
}

func TestUsenetIdentifyObfuscatedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	for _, value := range []string{"", "true", "false", "null", "0", "1", `"true"`, "[]", "{}", `false,"identify_obfuscated":true`} {
		config := `{"address":"localhost:563"`
		if value != "" {
			config += `,"identify_obfuscated":` + value
		}
		if err := os.WriteFile(path, []byte(config+"}"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadUsenetProviderConfig(path)
		switch value {
		case "", "true", "false":
			if err != nil || cfg.IdentifyObfuscated != (value == "true") {
				t.Fatalf("option %q: %v", value, err)
			}
		default:
			if err == nil {
				t.Errorf("accepted ambiguous or non-boolean value %q", value)
			}
		}
	}
}
