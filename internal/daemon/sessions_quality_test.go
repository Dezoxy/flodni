package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func qualityRequest(t *testing.T, method, scope string) *httptest.ResponseRecorder {
	t.Helper()
	return qualityRequestQuery(t, method, scope, "")
}

func qualityRequestQuery(t *testing.T, method, scope, query string) *httptest.ResponseRecorder {
	t.Helper()
	routes := apiauth.NewRegistrar()
	h := fillStubs(controlHandlers{}, http.NotFound)
	h.SessionQuality = sessionQualityHandler("/private")
	registerControlRoutes(routes, h)
	req := httptest.NewRequest(method, "/api/sessions/quality"+query, nil)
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
	return qualitySampleQuery(t, "", complete, count)
}

func qualitySampleQuery(t *testing.T, query string, complete bool, count int) (string, []map[string]any) {
	t.Helper()
	rec := qualityRequestQuery(t, "GET", "read", query)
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
		rows, complete := qualityReaders("/private", make([]byte, 32), true)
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

func checkQualityPending(t *testing.T, want ...int64) {
	t.Helper()
	_, rows := qualitySampleQuery(t, "?pending=1", true, len(want))
	for i, ms := range want {
		if len(rows[i]) != 9 || rows[i]["pending_ms"] != float64(ms) {
			t.Fatalf("reader %d: got %d fields and pending_ms=%v, want 9 and %d", i, len(rows[i]), rows[i]["pending_ms"], ms)
		}
	}
}

func TestSessionQualityPendingOptIn(t *testing.T) {
	setupDashboardPlayback(t)
	_, h := qualityTorrent("/private/fixture.mkv")
	t.Setenv("FLODNI_SESSION_QUALITY", "")
	if rec := qualityRequestQuery(t, "GET", "read", "?pending=1"); rec.Code != 404 {
		t.Fatal("query enabled a disabled endpoint")
	}
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	if rec := qualityRequestQuery(t, "GET", "metrics", "?pending=1"); rec.Code != 403 {
		t.Fatal("query bypassed read scope")
	}
	for _, query := range []string{"", "?pending=0", "?pending=true"} {
		_, rows := qualitySampleQuery(t, query, true, 1)
		if _, ok := rows[0]["pending_ms"]; ok || len(rows[0]) != 8 {
			t.Fatalf("query %q changed the default response", query)
		}
	}
	future := time.Now().Add(time.Hour)
	fuseReadsInFlight.Store(&future, h)
	defer fuseReadsInFlight.Delete(&future)
	checkQualityPending(t, 0)
	for range 127 {
		started := time.Now()
		fuseReadsInFlight.Store(&started, struct{}{})
		defer fuseReadsInFlight.Delete(&started)
	}
	checkQualityPending(t, 0)
	extra := time.Now()
	fuseReadsInFlight.Store(&extra, h)
	defer fuseReadsInFlight.Delete(&extra)
	qualitySampleQuery(t, "?pending=1", false, 0)
	qualitySample(t, true, 1)
}

func TestSessionQualityPendingTorrent(t *testing.T) {
	setupDashboardPlayback(t)
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	s, h := qualityTorrent("/private/fixture.mkv")
	h.size = s.size
	synctest.Test(t, func(t *testing.T) {
		old := readInnerCall
		defer func() { readInnerCall = old }()
		readInnerCall = func(_ *MkvHandle, ctx context.Context, _ []byte, _ int64) (fuse.ReadResult, syscall.Errno) {
			<-ctx.Done()
			return nil, syscall.EINTR
		}
		start := func(off int64) func() {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			done := make(chan syscall.Errno, 1)
			go func() {
				_, errno := h.Read(ctx, make([]byte, 1), off)
				done <- errno
			}()
			synctest.Wait()
			return func() {
				cancel()
				if errno := <-done; errno != syscall.EINTR {
					t.Fatalf("read returned %v", errno)
				}
			}
		}
		first := start(0)
		time.Sleep(15 * time.Millisecond)
		second := start(50)
		time.Sleep(2500 * time.Microsecond)
		checkQualityPending(t, 17)
		first()
		checkQualityPending(t, 2)
		second()
		checkQualityPending(t, 0)
		last := start(20)
		time.Sleep(time.Millisecond)
		sessions.Delete(h.path)
		checkQualityPending(t)
		sessions.Store(h.path, s)
		checkQualityPending(t, 1)
		reopened := &MkvHandle{path: h.path, openHash: h.openHash}
		app.activeHandles.Store(reopened, true)
		checkQualityPending(t)
		h.released.Store(true)
		checkQualityPending(t, 0)
		last()
	})
}

func TestSessionQualityPendingUsenet(t *testing.T) {
	setupDashboardPlayback(t)
	t.Setenv("FLODNI_SESSION_QUALITY", "1")
	video, source := newSequentialUsenetVideo(t)
	video.path = "usenet/release/fixture.mkv"
	synctest.Test(t, func(t *testing.T) {
		h := openSequentialUsenet(t, video)
		other := openSequentialUsenet(t, video)
		finish, _, done := blockSequentialUsenetRead(t, video, h, 0, errors.New("private failure"), "a@example.invalid")
		time.Sleep(10 * time.Millisecond)
		_, cancel, interrupted := blockSequentialUsenetRead(t, video, other, 4, nil, "b@example.invalid")
		time.Sleep(3 * time.Millisecond)
		checkQualityPending(t, 13, 3)
		finish()
		checkSequentialUsenetResult(t, done, syscall.EIO)
		checkQualityPending(t, 0, 3)
		cancel()
		checkSequentialUsenetResult(t, interrupted, syscall.EINTR)
		checkQualityPending(t, 0, 0)
		readSequentialUsenet(t, video, h, 0, 1, 1)
		readSequentialUsenet(t, video, h, 1, 1, 1)
		source.latestHint(t, 1, "b@example.invalid")
		time.Sleep(time.Millisecond)
		checkQualityPending(t, 0, 0)
		_, cancel, interrupted = blockSequentialUsenetRead(t, video, other, 8, nil, "c@example.invalid")
		time.Sleep(time.Millisecond)
		checkQualityPending(t, 0, 1)
		_ = other.Release(t.Context())
		openSequentialUsenet(t, video)
		checkQualityPending(t, 0, 0)
		cancel()
		checkSequentialUsenetResult(t, interrupted, syscall.EINTR)
	})
}
