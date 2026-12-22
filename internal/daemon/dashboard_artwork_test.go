package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
)

const artworkEnv = "FLODNI_DASHBOARD_PLEX_ARTWORK"
const artworkPath = "/api/dashboard/artwork"
const artworkHeader = "X-Flodni-Artwork"

func artworkVideo(fields string) string {
	return strings.Replace(plexPollVideo, "{", `{"ratingKey":"42",`+fields+",", 1)
}

func artworkJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	// A JPEG comment segment must not survive the decode and re-encode.
	return bytes.Join([][]byte{b.Bytes()[:2], {0xff, 0xfe, 0, 9}, []byte("private"), b.Bytes()[2:]}, nil)
}

func TestDashboardArtworkAccessAndLifetime(t *testing.T) {
	var calls atomic.Int32
	var body atomic.Value
	video := artworkVideo(`"art":"/library/metadata/42/art/123"`)
	body.Store(plexPollBody(video))
	in := artworkJPEG(t, 1280, 720)
	cfg, p, opens := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/status/sessions" {
			_, _ = io.WriteString(w, body.Load().(string))
			return
		}
		calls.Add(1)
		if r.Method != "GET" || r.RequestURI != "/base/library/metadata/42/art/123" || r.Header.Get("X-Plex-Token") != "fixture" || r.Header.Get("Accept") != "image/jpeg" {
			t.Error("unexpected Plex artwork request")
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(in)
	})
	old := processDashboardPlex.Swap(p)
	t.Cleanup(func() { processDashboardPlex.Store(old) })
	fx := authtest.New(t)
	routes := apiauth.NewRegistrar()
	routes.Handle(artworkPath, handleDashboardArtwork)
	gate := apiauth.Middleware("", nil, routes, apiauth.WithTokens(fx.Tokens), apiauth.WithPattern(routes.Pattern))
	get := func(scope, path string, keys ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if scope != "" {
			req.Header.Set("Authorization", "Bearer "+fx.Token[scope])
		}
		for _, key := range keys {
			req.Header.Add(artworkHeader, key)
		}
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, req)
		return w
	}
	t.Setenv(artworkEnv, "1")
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	app.auth = fx.Tokens
	t.Setenv(artworkEnv, "")
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	if calls.Load() != 0 {
		t.Fatal("fetched without authentication or opt-in")
	}
	t.Setenv(artworkEnv, "1")
	p.refresh(t.Context())
	current := func() string { return p.snapshot()[(*opens)[0]].ArtworkKey }
	if current() != "" || get("read", artworkPath, strings.Repeat("a", 32)).Code != 404 || calls.Load() != 0 {
		t.Fatal("request started a fetch or advertised an unavailable key")
	}
	p.loadArtwork(t.Context(), time.Now())
	key := current()
	if !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(key) {
		t.Fatal("expected random lowercase key")
	}
	if got, err := json.Marshal(p.snapshot()[(*opens)[0]]); err != nil || !bytes.Contains(got, []byte(`"artwork_key":"`+key+`"`)) || bytes.Contains(got, []byte("metadata")) {
		t.Fatal("wrong playback projection")
	}
	w := get("read", artworkPath, key)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("Cache-Control") != "no-store" || bytes.Contains(w.Body.Bytes(), []byte("private")) || w.Body.Len() > 256<<10 {
		t.Fatal("unsafe artwork response")
	}
	if info, err := jpeg.DecodeConfig(w.Body); err != nil || info.Width != 960 || info.Height != 540 {
		t.Fatal("wrong output dimensions")
	}
	for _, bad := range []*httptest.ResponseRecorder{
		get("", artworkPath, key), get("library", artworkPath, key), get("read", artworkPath), get("read", artworkPath, key, key),
		get("read", artworkPath+"?x=1", key), get("read", artworkPath+"?", key), get("read", "/api/dashboard/%61rtwork", key),
		get("read", artworkPath, "/private"), get("read", artworkPath, strings.Repeat("A", 32)),
	} {
		if bad.Code == http.StatusOK || bytes.Contains(bad.Body.Bytes(), []byte(key)) {
			t.Fatal("accepted invalid request or echoed private key")
		}
	}
	req := httptest.NewRequest("GET", artworkPath, nil)
	req.Header.Set(artworkHeader, key)
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatal("ungated handler served artwork")
	}
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	if current() != key || calls.Load() != 1 {
		t.Fatal("continuous sample rotated or re-fetched")
	}
	stale := *p.latest.Load()
	stale.at = time.Now().Add(-2 * dashboardPlexInterval)
	p.latest.Store(&stale)
	if get("read", artworkPath, key).Code != 404 {
		t.Fatal("stale key accepted")
	}
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	if current() == "" || current() == key {
		t.Fatal("stale sample reused")
	}
	key = current()
	(*opens)[0].OpenedAt++
	if get("read", artworkPath, key).Code != 404 {
		t.Fatal("reopen accepted old key")
	}
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	if current() == "" || current() == key {
		t.Fatal("reopen reused key")
	}
	key = current()
	copyCfg := *cfg
	globalConfig.Store(&copyCfg)
	if get("read", artworkPath, key).Code != 404 {
		t.Fatal("config change accepted old key")
	}
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	key = current()
	body.Store(plexPollBody(video, video))
	p.refresh(t.Context())
	if key == "" || get("read", artworkPath, key).Code != 404 {
		t.Fatal("ambiguous sample accepted key")
	}
}

func TestDashboardArtworkPaths(t *testing.T) {
	var body atomic.Value
	var calls atomic.Int32
	_, p, opens := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/status/sessions" {
			_, _ = io.WriteString(w, body.Load().(string))
			return
		}
		calls.Add(1)
		if r.RequestURI != "/base/library/metadata/91/art/42" {
			t.Error("wrong art path")
		}
		http.Redirect(w, r, "/private", 302)
	})
	app.controlToken = "synthetic"
	t.Setenv(artworkEnv, "1")
	for _, art := range []string{"https://example.invalid/a", "//example.invalid", "/library/metadata/91/art/42", "/library/metadata/42/art/0", "/library/metadata/42/art/42/..", "/library/metadata/42/art/42?query", "/library/metadata/42/art/%34", "/library/metadata/42/art/42#private", "/library/metadata/42/art/042", "/library/metadata/42/thumb/42"} {
		body.Store(plexPollBody(artworkVideo(`"art":"` + art + `"`)))
		p.refresh(t.Context())
		p.loadArtwork(t.Context(), time.Now())
	}
	body.Store(plexPollBody(artworkVideo(`"art":{"bad":true}`)))
	p.refresh(t.Context())
	if p.snapshot()[(*opens)[0]].State != "paused" || calls.Load() != 0 {
		t.Fatal("invalid art broke playback or triggered fetch")
	}
	body.Store(plexPollBody(artworkVideo(`"type":"episode","grandparentRatingKey":91,"grandparentArt":"/library/metadata/91/art/42"`)))
	p.refresh(t.Context())
	now := time.Now()
	for _, elapsed := range []time.Duration{0, time.Second, time.Minute, 2 * time.Minute} {
		p.loadArtwork(t.Context(), now.Add(elapsed))
	}
	if calls.Load() != 2 || p.snapshot()[(*opens)[0]].ArtworkKey != "" {
		t.Fatal("redirect followed, retry unbounded, or failed download published")
	}
}

func TestDashboardArtworkCancellation(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/status/sessions" {
			_, _ = io.WriteString(w, plexPollBody(artworkVideo(`"art":"/library/metadata/42/art/123"`)))
			return
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	app.controlToken = "synthetic"
	t.Setenv(artworkEnv, "1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { p.run(ctx); close(done) }()
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("no worker")
	}
	if len(p.snapshot()) != 1 {
		t.Error("artwork blocked playback")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker failed to stop")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Plex request not cancelled")
	}
	if p.latest.Load() != nil {
		t.Fatal("session retained after shutdown")
	}
}

func TestDashboardArtworkInFlightReopen(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	body := artworkJPEG(t, 8, 8)
	_, p, opens := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/status/sessions" {
			_, _ = io.WriteString(w, plexPollBody(artworkVideo(`"art":"/library/metadata/42/art/123"`)))
			return
		}
		close(started)
		select {
		case <-release:
			_, _ = w.Write(body)
		case <-r.Context().Done():
		}
	})
	app.controlToken = "synthetic"
	t.Setenv(artworkEnv, "1")
	var generation atomic.Uint64
	generation.Store(1)
	reader := (*opens)[0]
	p.open = func() []dashboardPlexOpen {
		current := reader
		current.ID = generation.Load()
		return []dashboardPlexOpen{current}
	}
	p.refresh(t.Context())
	pending := p.snapshot()[reader].artwork
	done := make(chan struct{})
	go func() { p.loadArtwork(t.Context(), time.Now()); close(done) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing artwork request")
	}
	generation.Add(1)
	p.refresh(t.Context())
	close(release)
	<-done
	reader.ID = 2
	if pending.ready.Load() != nil || p.snapshot()[reader].ArtworkKey != "" {
		t.Fatal("published an old fetch on a new open")
	}
}

func TestDashboardArtworkInputLimits(t *testing.T) {
	small := artworkJPEG(t, 16, 9)
	oversized := append(small, make([]byte, artworkInputLimit)...)
	for _, test := range []struct {
		name string
		body []byte
	}{
		{"not JPEG", []byte("private")},
		{"truncated JPEG", small[:len(small)/2]},
		{"excess width", artworkJPEG(t, 4097, 1)},
		{"excess height", artworkJPEG(t, 1, 4097)},
		{"excess pixels", artworkJPEG(t, 3000, 3000)},
		{"excess payload", oversized},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/jpeg")
				w.(http.Flusher).Flush()
				_, _ = w.Write(test.body)
			})
			if image := p.fetchArtwork(t.Context(), gc().Plex.URL, "fixture"); image != nil {
				t.Fatal("published invalid artwork")
			}
		})
	}
}

func TestDashboardArtworkActiveSessionOnly(t *testing.T) {
	var body atomic.Value
	_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/status/sessions" {
			t.Error("unexpected artwork request")
		}
		_, _ = io.WriteString(w, body.Load().(string))
	})
	app.controlToken = "synthetic"
	t.Setenv(artworkEnv, "1")
	video := artworkVideo(`"art":"/library/metadata/42/art/123"`)
	for _, state := range []string{"", "stopped", "buffering", "unknown"} {
		body.Store(plexPollBody(strings.Replace(video, "paused", state, 1)))
		p.refresh(t.Context())
		p.loadArtwork(t.Context(), time.Now())
	}
}
