package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
	"flodni/internal/config"
	"flodni/internal/promtext"
	"flodni/internal/usenet"
)

func TestUsenetScheduleScopeAndGate(t *testing.T) {
	newTestApp(t)
	fx := authtest.New(t)
	dir := t.TempDir()
	source := &nzbCheckSource{}
	lib, err := usenet.Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	u := &usenetRuntime{enabled: true, library: lib}
	t.Setenv("FLODNI_USENET_SCHEDULED_RECHECKS", "")
	u.startSchedule(dir, fx.Tokens)
	if u.schedule != nil {
		t.Fatal("enabled by default")
	}
	t.Setenv("FLODNI_USENET_SCHEDULED_RECHECKS", "1")
	legacy, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	u.startSchedule(dir, legacy)
	if u.schedule != nil {
		t.Fatal("enabled without scoped auth")
	}
	u.startSchedule(dir, fx.Tokens)
	defer u.schedule.close()
	s := u.schedule
	if s == nil || !s.ready.Load() {
		t.Fatal("did not enable")
	}
	routes := apiauth.NewRegistrar()
	h := fillStubs(controlHandlers{}, func(http.ResponseWriter, *http.Request) { t.Fatal("wrong handler") })
	h.LibraryNZBSchedule = s.handle
	h.LibraryNZBCheck = newNZBCheckHandler(u)
	registerControlRoutes(routes, h)
	gate := newControlGate(routes, fx.Tokens, nil, &config.Config{})
	request := func(path, token, body string, want int) {
		req := httptest.NewRequest(http.MethodPost, "/api/library/nzb/check"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+fx.Token[token])
		}
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), rel.ID) {
			t.Fatalf("status %d want %d", rec.Code, want)
		}
	}
	body := `{"ids":["` + rel.ID + `"],"observed_at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}`
	request("/schedule", "", body, 401)
	request("/schedule", "read", body, 403)
	request("/schedule", "library", body, 204)
	manual := `{"id":"` + rel.ID + `"}`
	calls := 0
	source.check = func(ctx context.Context) error {
		calls++
		request("", "library", manual, 429)
		return ctx.Err()
	}
	prev := piecePressure.active.Swap(true)
	defer piecePressure.active.Store(prev)
	s.tick(t.Context())
	piecePressure.active.Store(false)
	open := openUsenetSession("fixture", 1)
	s.tick(t.Context())
	open.release()
	if calls != 0 {
		t.Fatal("did not yield to pressure or playback")
	}
	s.tick(t.Context())
	if calls != 1 || s.available.Load() != 1 || source.calls != 2 {
		t.Fatal("scheduled check did not reuse stored selection")
	}
	request("", "library", manual, 200)
	if calls != 2 || s.available.Load() != 1 {
		t.Fatal("manual recheck changed")
	}
	var w promtext.Writer
	collectScheduleProm(&w, s)
	out := string(w.Bytes())
	if !strings.Contains(out, `flodni_usenet_scheduled_rechecks_total{outcome="available"} 1`) || strings.Contains(out, rel.ID) {
		t.Fatal("missing or identifying metrics")
	}
	reopened, err := usenet.Open(dir, source)
	if err != nil || reopened.Status() != lib.Status() {
		t.Fatal("cooldown storage interfered with catalog loading")
	}
}
