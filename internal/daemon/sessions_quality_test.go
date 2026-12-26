package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
)

func qualityRequest(t *testing.T, method, scope string) *httptest.ResponseRecorder {
	t.Helper()
	routes := apiauth.NewRegistrar()
	h := fillStubs(controlHandlers{}, http.NotFound)
	h.SessionQuality = sessionQualityHandler("/private")
	registerControlRoutes(routes, h)
	req := httptest.NewRequest(method, "/api/sessions/quality", nil)
	opts := []apiauth.Option{apiauth.WithPattern(routes.Pattern)}
	if scope == "open" {
		req.Header.Set("Authorization", "Bearer ignored")
	} else {
		fx := authtest.New(t)
		opts = append(opts, apiauth.WithTokens(fx.Tokens))
		if scope != "" {
			req.Header.Set("Authorization", "Bearer "+fx.Token[scope])
		}
	}
	rec := httptest.NewRecorder()
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	apiauth.Middleware("", logger, routes, opts...).ServeHTTP(rec, req)
	if method == http.MethodGet && (rec.Code == 200 || rec.Code == 404) && logs.Len() != 0 {
		t.Fatal("quality read unexpectedly logged")
	}
	return rec
}

func TestSessionQualityOptIn(t *testing.T) {
	setupDashboardPlayback(t)
	qualityTorrent("/private/fixture.mkv")
	for _, value := range []string{"", "0", "true", " 1", "1 "} {
		t.Setenv("FLODNI_SESSION_QUALITY", value)
		rec := qualityRequest(t, "GET", "read")
		if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("setting %q: expected empty no-store 404, got %d", value, rec.Code)
		}
		if got := qualityRequest(t, "GET", "open").Code; got != http.StatusForbidden {
			t.Errorf("setting %q bypassed authentication: %d", value, got)
		}
	}
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	qualitySample(t, true, 1)
}

func TestSessionQualityAuth(t *testing.T) {
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	setupDashboardPlayback(t)
	for _, tc := range []struct {
		method, scope string
		want          int
	}{
		{"GET", "open", 403}, {"GET", "", 401}, {"GET", "metrics", 403},
		{"GET", "library", 403}, {"GET", "read", 200}, {"GET", "admin", 200},
		{"POST", "admin", 405}, {"HEAD", "admin", 405}, {"PUT", "read", 403},
	} {
		rec := qualityRequest(t, tc.method, tc.scope)
		if rec.Code != tc.want || (rec.Code != 200 && strings.Contains(rec.Body.String(), `"key"`)) {
			t.Errorf("%s %q: HTTP %d, want %d without disclosure", tc.method, tc.scope, rec.Code, tc.want)
		}
		if (rec.Code == 200 || rec.Code == 405 || tc.scope == "open") && rec.Header().Get("Cache-Control") != "no-store" {
			t.Error("cacheable session response")
		}
		if tc.want == 405 && rec.Header().Get("Allow") != "GET" {
			t.Error("expected GET only")
		}
	}
}

func qualitySample(t *testing.T, complete bool, count int) (string, []map[string]any) {
	t.Helper()
	rec := qualityRequest(t, "GET", "read")
	var got map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got) != 3 || got["complete"] != complete {
		t.Fatalf("unexpected sample: %d %v", rec.Code, got)
	}
	for _, secret := range []string{"private", "fixture", "release", dashboardTestHash, "viewer"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("leaked %q", secret)
		}
	}
	key, _ := got["key"].(string)
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 || strings.ToLower(key) != key {
		t.Fatal("invalid key")
	}
	rows, ok := got["readers"].([]any)
	if !ok || len(rows) != count {
		t.Fatalf("got %d readers, want %d in array", len(rows), count)
	}
	var readers []map[string]any
	for _, row := range rows {
		readers = append(readers, row.(map[string]any))
	}
	return key, readers
}

func qualityTorrent(path string) (*TTFFSession, *MkvHandle) {
	s := openAheadSession(path, 100, 1, -1, time.Minute)
	s.hash, s.id = dashboardTestHash, sessionSeq.Add(1)
	h := &MkvHandle{path: path, openHash: s.hash}
	app.activeHandles.Store(h, true)
	return s, h
}

func TestSessionQualityReaders(t *testing.T) {
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	setupDashboardPlayback(t)
	const torrent = "folder/Téli fixture.mkv"
	const path = "usenet/release/fixture.mkv"
	s, h := qualityTorrent("/private/" + torrent)
	s.confirmed.Store(true)
	s.stallCount.Store(3)
	s.seekStalls.Store(1)
	s.failedReads.Store(2)
	u := openUsenetSession(path, 100)
	defer u.release()
	v := openUsenetSession(path, 100)
	defer v.release()
	u.record(time.Now().Add(-2*ttffStallDuration), 0, 1, true, 0)
	key, rows := qualitySample(t, true, 3)
	raw, _ := hex.DecodeString(key)
	want := func(source, path string, id uint64, opened int64, confirmed bool, stalls, seek, failed float64) map[string]any {
		mac := hmac.New(sha256.New, raw)
		_, _ = mac.Write([]byte(path))
		return map[string]any{"source": source, "file_key": hex.EncodeToString(mac.Sum(nil)),
			"id": float64(id), "opened_at": time.Unix(0, opened).UTC().Format(time.RFC3339Nano),
			"confirmed": confirmed, "stalls": stalls, "stalls_after_seek": seek, "failed_reads": failed}
	}
	expected := []map[string]any{
		want("torrent", torrent, s.id, s.openedAt.Load(), true, 3, 1, 2),
		want("usenet", path, u.view.ID, u.view.OpenedAt, false, 1, 1, 0),
		want("usenet", path, v.view.ID, v.view.OpenedAt, false, 0, 0, 0),
	}
	if !reflect.DeepEqual(rows, expected) || s.id == 0 || u.view.ID == 0 || v.view.ID == u.view.ID {
		t.Fatal("unexpected reader fields, identities or HMAC")
	}
	next, again := qualitySample(t, true, 3)
	if next == key || again[0]["file_key"] == rows[0]["file_key"] {
		t.Fatal("reused key")
	}
	v.release()
	dup := &MkvHandle{path: s.path, openHash: s.hash}
	app.activeHandles.Store(dup, true)
	_, remaining := qualitySample(t, true, 1)
	if remaining[0]["source"] != "usenet" {
		t.Fatal("ambiguous torrent obscured independent handle")
	}
	dup.released.Store(true)
	u.release()
	s.confirmed.Store(false)
	_, remaining = qualitySample(t, true, 1)
	if remaining[0]["confirmed"] != false {
		t.Error("unconfirmed torrent reported as confirmed")
	}
	s.confirmed.Store(true)
	s.playStopped.Store(true)
	qualitySample(t, true, 0)
	s.playStopped.Store(false)
	s.closed.Store(true)
	qualitySample(t, true, 0)
	s.closed.Store(false)
	h.released.Store(true)
	qualitySample(t, true, 0)
}

func TestSessionQualityBoundaries(t *testing.T) {
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	setupDashboardPlayback(t)
	for _, bad := range []string{"../escape", "/absolute", "usenet/../escape", "usenet/a//b", "usenet/a/\xff", "usenet/a/\x00", "usenet/a/\\b", "usenet/a/" + strings.Repeat("x", 4096)} {
		u := openUsenetSession(bad, 1)
		qualitySample(t, false, 0)
		u.release()
	}
	for _, bad := range []string{"/outside/file", "/private/../private/file", "/private"} {
		_, h := qualityTorrent(bad)
		qualitySample(t, false, 0)
		app.activeHandles.Delete(h)
	}
	for i := range 64 {
		qualityTorrent(fmt.Sprintf("/private/%d.mkv", i))
	}
	qualitySample(t, true, 64)
	u := openUsenetSession("usenet/a/b", 1)
	defer u.release()
	qualitySample(t, false, 0)
	u.release()
	qualityTorrent("/private/extra.mkv")
	qualitySample(t, false, 0)
}

func TestSessionQualityEligibility(t *testing.T) {
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	setupDashboardPlayback(t)
	scopes, err := apiauth.ParseScopes("metrics")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/quality", nil)
	req = req.WithContext(apiauth.WithIdentity(req.Context(), apiauth.Identity{Scopes: scopes}))
	rec := httptest.NewRecorder()
	sessionQualityHandler("/private")(rec, req)
	if rec.Code != 403 || rec.Body.Len() != 0 {
		t.Fatal("direct handler must enforce the read scope")
	}
	orphan := openAheadSession("/private/orphan.mkv", 100, 1, -1, time.Minute)
	orphan.confirmed.Store(true)
	app.activeHandles.Store(&MkvHandle{path: "/private/pending.mkv"}, true)
	s, h := qualityTorrent("/private/replaced.mkv")
	s.hash = "prior"
	qualitySample(t, true, 0)
	h.released.Store(true)
	for range 126 {
		h := &MkvHandle{}
		h.released.Store(true)
		app.activeHandles.Store(h, true)
	}
	qualitySample(t, true, 0)
	last := &MkvHandle{}
	last.released.Store(true)
	app.activeHandles.Store(last, true)
	qualitySample(t, false, 0)
}

func TestSessionQualityConcurrentRelease(t *testing.T) {
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	setupDashboardPlayback(t)
	const path = "usenet/release/fixture.mkv"
	stable := openUsenetSession(path, 100)
	defer stable.release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			other := openUsenetSession(path, 100)
			stable.record(time.Now(), 0, 1, false, 0)
			other.release()
		}
	}()
	for range 200 {
		rows, complete := qualityReaders("/private", make([]byte, 32))
		if !complete && len(rows) > 0 {
			t.Error("exposed partial sample")
		}
		if complete && (len(rows) < 1 || len(rows) > 2 || rows[0].ID != stable.view.ID) {
			t.Error("lost stable handle or retained history")
		}
	}
	<-done
	qualitySample(t, true, 1)
}
