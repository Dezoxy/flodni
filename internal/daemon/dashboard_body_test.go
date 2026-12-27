package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
)

func TestDashboardBodyEvidence(t *testing.T) {
	a := setupDashboardStorage(t)
	scopes, err := apiauth.ParseScopes("read")
	if err != nil {
		t.Fatal(err)
	}
	read := func() any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil)
		req = req.WithContext(apiauth.WithIdentity(req.Context(), apiauth.Identity{Scopes: scopes}))
		rec := httptest.NewRecorder()
		handleDashboard(rec, req)
		var data map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &data) != nil {
			t.Fatal("summary failed")
		}
		return data["usenet_body"]
	}
	if read() != nil {
		t.Fatal("disabled Usenet disclosed provider data")
	}
	p, err := usenet.NewProvider(t.Context(), "127.0.0.1:1", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	lib, err := usenet.Open(t.TempDir(), p)
	if err != nil {
		t.Fatal(err)
	}
	a.usenet = &usenetRuntime{library: lib, enabled: true}
	if _, ok := getDashboard(t)["usenet_body"]; ok {
		t.Fatal("open listener disclosed provider data")
	}
	want := map[string]any{"samples": 0.0, "verified": 0.0, "missing": 0.0, "invalid": 0.0, "timeout": 0.0, "canceled": 0.0, "unconfirmed": 0.0, "latest": "none", "age_seconds": nil, "verified_age_seconds": nil}
	if !reflect.DeepEqual(read(), want) {
		t.Fatal("idle provider fields outside allowlist or unavailable")
	}
	a.usenet.enabled = false
	if read() != nil {
		t.Fatal("disabled provider data disclosed")
	}
}
