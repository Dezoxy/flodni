package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
	"flodni/internal/config"
)

const (
	readinessRoute = "/api/library/readiness"
	readinessBody  = `{"hash":"12345678aaaaaaaaaaaaaaaaaaaaaaaa87654321","file_index":1,"size":52428800,"fuse_path":"movies/Example_1080p_87654321.mkv"}`
)

func TestReadinessRequiresScopedLibraryAccess(t *testing.T) {
	fx := authtest.New(t)
	open, err := apiauth.Load(apiauth.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		on     bool
		tokens *apiauth.Tokens
		bearer string
		status int
	}{
		{"disabled", false, fx.Tokens, fx.Token["admin"], 404},
		{"open", true, open, "", 404},
		{"legacy", true, legacy, "fixture", 404},
		{"anonymous", true, fx.Tokens, "", 401},
		{"read", true, fx.Tokens, fx.Token["read"], 403},
		{"engine", true, fx.Tokens, fx.Token["engine"], 403},
		{"upload", true, fx.Tokens, fx.Token["upload"], 403},
		{"library", true, fx.Tokens, fx.Token["library"], 200},
		{"admin", true, fx.Tokens, fx.Token["admin"], 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			routes := apiauth.NewRegistrar()
			routes.Handle(readinessRoute, readinessHandler(tc.on, tc.tokens, func(ctx context.Context, target readinessTarget) string {
				calls++
				if id, ok := apiauth.IdentityFrom(ctx); !ok || !id.Scopes.Has(apiauth.ScopeLibrary) || target.FileIndex != 1 || target.Size != 52428800 {
					t.Fatal("wrong readiness identity or target")
				}
				return "sampled"
			}))
			req := httptest.NewRequest(http.MethodPost, readinessRoute, strings.NewReader(readinessBody))
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			rec := httptest.NewRecorder()
			newControlGate(routes, tc.tokens, nil, &config.Config{}).ServeHTTP(rec, req)
			if rec.Code != tc.status || (calls == 1) != (tc.status == 200) {
				t.Fatalf("status %d, calls %d", rec.Code, calls)
			}
		})
	}
}

func TestReadinessStrictRequestAndFixedResponse(t *testing.T) {
	fx := authtest.New(t)
	calls := 0
	outcome := "sampled"
	handle := readinessHandler(true, fx.Tokens, func(ctx context.Context, target readinessTarget) string {
		calls++
		return outcome
	})
	request := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, readinessRoute, strings.NewReader(body))
		scopes, err := apiauth.ParseScopes("library")
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handle(rec, req.WithContext(apiauth.WithIdentity(req.Context(), apiauth.Identity{Name: "fixture", Scopes: scopes})))
		return rec
	}
	if rec := request("GET", ""); rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Fatal("method gate missing")
	}
	bare := httptest.NewRecorder()
	handle(bare, httptest.NewRequest("POST", readinessRoute, strings.NewReader(readinessBody)))
	if bare.Code != 403 {
		t.Errorf("missing gate identity returned %d", bare.Code)
	}
	full := readinessBody + strings.Repeat(" ", 4096-len(readinessBody))
	for _, body := range []string{
		"", "null", "[]", "{}", readinessBody + "{}", readinessBody + "!", full + " ",
		`{"extra":"private",` + readinessBody[1:],
		`{"size":12,` + readinessBody[1:],
		`{"\u0073ize":12,` + readinessBody[1:],
		strings.Replace(readinessBody, "hash", "HASH", 1),
		strings.Replace(readinessBody, "52428800", "null", 1),
		strings.Replace(readinessBody, "52428800", "1.5", 1),
		strings.Replace(readinessBody, "movies/", "/private/", 1),
		strings.Replace(readinessBody, "movies/", "movies/../", 1),
		strings.Replace(readinessBody, "Example", "\xff", 1),
	} {
		if rec := request("POST", body); rec.Code != 400 || rec.Body.String() != "invalid readiness request\n" {
			t.Errorf("invalid input returned %d %q", rec.Code, rec.Body.String())
		}
	}
	if calls != 0 {
		t.Fatal("invalid request reached the helper")
	}
	for _, result := range []string{"sampled", "mismatch", "unavailable", "timeout", "busy", "private error /path"} {
		outcome = result
		if result == "private error /path" {
			result = "unavailable"
		}
		rec := request("POST", full)
		if rec.Code != 200 || rec.Header().Values("X-Flodni-Readiness-Reason") != nil || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != fmt.Sprintf("{\"outcome\":%q}\n", result) {
			t.Errorf("unexpected response %d %q", rec.Code, rec.Body.String())
		}
	}
	for _, reason := range []string{"playback_guard", "missing_header", "helper_failure"} {
		outcome = reason
		rec := request("POST", full)
		values := rec.Header().Values("X-Flodni-Readiness-Reason")
		if rec.Code != 200 || len(values) != 1 || values[0] != reason || rec.Body.String() != "{\"outcome\":\"unavailable\"}\n" {
			t.Errorf("reason %s returned %d %v %q", reason, rec.Code, values, rec.Body.String())
		}
	}
	if calls != 9 {
		t.Fatalf("got %d calls to helper", calls)
	}
}

func TestTorrentImportReadinessIsStartupOnly(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			setting := fmt.Sprintf(`"torrent_import_readiness":%t`, enabled)
			change := fmt.Sprintf(`"torrent_import_readiness":%t`, !enabled)
			s := newScopedFixture(t, ","+setting)
			if code, _ := s.do("POST", "/api/config", s.fx.Token["admin"], "{"+change+"}"); code != 403 {
				t.Fatalf("panel edit returned %d", code)
			}
			edit := strings.Replace(readCfgFile(t, s.cfgPath), setting, change, 1)
			if err := os.WriteFile(s.cfgPath, []byte(edit), 0600); err != nil {
				t.Fatal(err)
			}
			for _, post := range []string{"{}", "{" + setting + "}", "{" + change + "}"} {
				if code, _ := s.do("POST", "/api/config", s.fx.Token["admin"], post); code != 200 {
					t.Fatalf("save returned %d", code)
				}
				if loadCfg(t).TorrentImportReadiness == enabled || gc().TorrentImportReadiness != enabled {
					t.Fatal("panel save lost pending edit or changed running opt-in")
				}
			}
		})
	}
}
