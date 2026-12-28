package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/config"
)

const plexPollEnv = "FLODNI_DASHBOARD_PLEX_SESSIONS"

const plexPollVideo = `{"viewOffset":0,"duration":60000,"sessionKey":"private",
 "Player":{"title":"Front TV","state":"paused","product":"Plex Web","address":"private","machineIdentifier":"private"},
 "User":{"title":"private"},"Media":[{"videoCodec":"hevc","audioCodec":"aac","videoResolution":"4k",
 "Part":[{"file":"/media/a/movie.mkv","decision":"directplay"}]}]}`

func plexPollBody(videos ...string) string {
	return fmt.Sprintf(`{"MediaContainer":{"size":%d,"Metadata":[%s]}}`, len(videos), strings.Join(videos, ","))
}

func plexPollSetup(t *testing.T, handler http.HandlerFunc) (*config.Config, *dashboardPlexPoller, *[]dashboardPlexOpen) {
	t.Helper()
	newTestApp(t)
	prev := gc()
	t.Cleanup(func() { globalConfig.Store(prev) })
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	cfg := &config.Config{FuseMountPath: "/virtual", PlexPathMap: map[string]string{"/media": "/virtual"}}
	cfg.Plex.URL, cfg.Plex.Token = s.URL+"/base/", "fixture"
	globalConfig.Store(cfg)
	t.Setenv(plexPollEnv, "1")
	t.Setenv(playerEnv, "1")
	t.Setenv(viewerEnv, "")
	open := []dashboardPlexOpen{{Path: "/virtual/a/movie.mkv", ID: 1, OpenedAt: 100}}
	p := newDashboardPlexPoller(func() []dashboardPlexOpen { return open })
	t.Cleanup(p.client.CloseIdleConnections)
	return cfg, p, &open
}

func TestDashboardPlexOptIn(t *testing.T) {
	var requests atomic.Int32
	cfg, p, open := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "GET" || r.RequestURI != "/base/status/sessions" || r.Header.Get("X-Plex-Token") != "fixture" || r.Header.Get("Accept") != "application/json" {
			t.Error("unexpected request")
		}
		_, _ = io.WriteString(w, plexPollBody(plexPollVideo))
	})
	reader := (*open)[0]
	for _, opt := range []string{"", "true", "0", "01"} {
		t.Setenv(plexPollEnv, opt)
		p.refresh(t.Context())
	}
	t.Setenv(plexPollEnv, "1")
	base := cfg.Plex.URL
	for _, bad := range []string{"", base + "?x=1", base + "#fragment", strings.Replace(base, "//", "//name@", 1)} {
		cfg.Plex.URL = bad
		p.refresh(t.Context())
	}
	cfg.Plex.URL = base
	cfg.Plex.Token = ""
	p.refresh(t.Context())
	cfg.Plex.Token = "fixture"
	*open = nil
	p.refresh(t.Context())
	*open = make([]dashboardPlexOpen, dashboardSessionLimit+1)
	(*open)[0] = reader
	p.refresh(t.Context())
	if requests.Load() != 0 {
		t.Fatal("polled when disabled, idle, incomplete or misconfigured")
	}
	*open = []dashboardPlexOpen{reader}
	p.refresh(t.Context())
	got := p.snapshot()[reader]
	if got.PositionMS == nil || *got.PositionMS != 0 || got.DurationMS == nil || *got.DurationMS != 60000 || got.State != "paused" || got.PlayerLabel != "Front TV" || got.Client != "Plex Web" || got.Decision != "directplay" || got.Resolution != "4k" || got.VideoCodec != "hevc" || got.AudioCodec != "aac" {
		t.Fatalf("unexpected projection: %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil || strings.Contains(string(b), "private") || strings.Contains(string(b), "movie") || requests.Load() != 1 {
		t.Fatal("unsafe or extra read")
	}
	t.Setenv(playerEnv, "")
	if p.snapshot()[reader].PlayerLabel != "" {
		t.Fatal("label after opt-out")
	}
	p.refresh(t.Context())
	if p.snapshot()[reader].PlayerLabel != "" {
		t.Fatal("label without opt-in")
	}
	t.Setenv(plexPollEnv, "")
	if len(p.snapshot()) != 0 {
		t.Fatal("data after opt-out")
	}
}

func TestDashboardPlexAmbiguityAndExpiry(t *testing.T) {
	var body atomic.Value
	body.Store(plexPollBody(plexPollVideo))
	cfg, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body.Load().(string)) })
	reader := (*open)[0]
	p.refresh(t.Context())
	if len(p.snapshot()) != 1 {
		t.Fatal("no sample")
	}
	for _, other := range [][]dashboardPlexOpen{
		nil,
		{{Path: reader.Path, ID: 2, OpenedAt: 100}},
		{{Path: reader.Path, ID: 1, OpenedAt: 101}},
		{reader, {Path: reader.Path, ID: 2, OpenedAt: 100}},
		append([]dashboardPlexOpen{reader}, make([]dashboardPlexOpen, dashboardSessionLimit)...),
	} {
		*open = other
		if len(p.snapshot()) != 0 {
			t.Fatal("sample crossed reader lifetime or ambiguous opens")
		}
	}
	*open = []dashboardPlexOpen{reader}
	replacement := *cfg
	globalConfig.Store(&replacement)
	if len(p.snapshot()) != 0 {
		t.Fatal("sample crossed config reload")
	}
	globalConfig.Store(cfg)
	p.refresh(t.Context())
	if len(p.snapshotAt(time.Now().Add(time.Minute))) != 0 {
		t.Fatal("stale playback")
	}
	for _, invalid := range []string{
		plexPollBody(plexPollVideo, plexPollVideo),
		plexPollBody(plexPollVideo, strings.Replace(plexPollVideo, `"Part":[`, `"Part":[{"file":"/other"},`, 1)),
		plexPollBody(strings.Replace(plexPollVideo, "/a/", "/b/", 1)),
		plexPollBody(strings.Replace(plexPollVideo, "paused", "stopped", 1)),
		strings.Replace(plexPollBody(plexPollVideo), `"size":1`, `"size":2`, 1),
		plexPollBody(plexPollVideo) + "{}",
		plexPollBody(plexPollVideo) + strings.Repeat(" ", dashboardPlexMaxBody),
		plexPollBody(), "malformed",
	} {
		body.Store(invalid)
		p.refresh(t.Context())
		if len(p.snapshot()) != 0 {
			t.Fatal("ambiguous, stale or invalid sample")
		}
	}
}

func TestDashboardPlexLibraryMapping(t *testing.T) {
	root := t.TempDir()
	matcher := subtitlePartMatcher{mount: "/virtual", pathMap: map[string]string{"/plex": "/other", "/plex/lib": root, "/plex/cloud": "/virtual"}}
	for name, target := range map[string]string{
		"movie.mkv": "/plex/cloud/a/movie.mkv", "relative.mkv": "../cloud/a/movie.mkv",
		"external.mkv": "/other/a/movie.mkv", "parent": root, "dirty.mkv": "x/../cloud/a/movie.mkv",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/virtual/a/movie.mkv", "/plex/cloud/a/movie.mkv", "/plex/lib/movie.mkv", "/plex/lib/relative.mkv"} {
		if got := dashboardPlexPath(&matcher, path); got != "/virtual/a/movie.mkv" {
			t.Errorf("%q mapped to %q", path, got)
		}
	}
	for _, path := range []string{"/plex/lib/parent/movie.mkv", "/plex/lib/dirty.mkv", "/plex/lib/external.mkv", "/plex/lib/../lib/movie.mkv", "/plex/library/movie.mkv", "movie.mkv", "/virtual2/a/movie.mkv", "/plex/lib/missing.mkv"} {
		if got := dashboardPlexPath(&matcher, path); got != "" {
			t.Errorf("%q mapped to %q", path, got)
		}
	}
}

func TestDashboardPlexPrivacy(t *testing.T) {
	video := `{"viewOffset":-1,"duration":0,"Player":{"title":"192.0.2.1","state":"private","product":"private"},
 "Media":[{"videoCodec":"private","audioCodec":"private","videoResolution":"private","Part":[{"file":"/media/a/movie.mkv","decision":"private"}]}]}`
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, plexPollBody(video)) })
	p.refresh(t.Context())
	got := p.snapshot()[(*open)[0]]
	if got.PositionMS != nil || got.DurationMS != nil || got.State != "unknown" || got.Client != "unknown" || got.PlayerLabel != "" || got.Decision != "unknown" || got.VideoCodec != "unknown" || got.AudioCodec != "unknown" || got.Resolution != "unknown" {
		t.Fatal("unknown metadata leaked")
	}
}

func TestDashboardPlexRedirectAndShutdown(t *testing.T) {
	var calls atomic.Int32
	finished := make(chan struct{})
	_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/redirect" {
			t.Error("followed redirect")
			return
		}
		if calls.Load() == 1 {
			http.Redirect(w, r, "/redirect", http.StatusFound)
			return
		}
		close(finished)
		<-r.Context().Done()
	})
	p.refresh(t.Context())
	if calls.Load() != 1 || len(p.snapshot()) != 0 || p.client.Timeout <= 0 || p.client.Timeout > 3*time.Second {
		t.Fatal("unsafe request policy")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); p.run(ctx) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("no poll")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poll continued after cancellation")
	}
}

func TestDashboardPlexLimitsAndDecision(t *testing.T) {
	var body atomic.Value
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body.Load().(string)) })
	reader := (*open)[0]
	video := strings.Replace(plexPollVideo, "paused", "playing", 1)
	video = strings.Replace(video, `"viewOffset":0`, `"viewOffset":60001,"TranscodeSession":{"videoDecision":"copy","audioDecision":"transcode"}`, 1)
	videos := []string{video}
	for i := 1; i < dashboardSessionLimit; i++ {
		path := fmt.Sprintf("/virtual/%d/movie.mkv", i)
		*open = append(*open, dashboardPlexOpen{Path: path, ID: uint64(i + 1), OpenedAt: 100})
		videos = append(videos, strings.Replace(plexPollVideo, "/media/a/movie.mkv", path, 1))
	}
	data := plexPollBody(videos...)
	data += strings.Repeat(" ", dashboardPlexMaxBody-len(data))
	body.Store(data)
	p.refresh(t.Context())
	rows := p.snapshot()
	if len(rows) != dashboardSessionLimit || rows[reader].Decision != "transcode" || rows[reader].State != "playing" || rows[reader].PositionMS != nil {
		t.Fatal("incorrect projection at the limit")
	}
	for _, over := range []string{data + " ", plexPollBody(append(videos, video)...)} {
		body.Store(over)
		p.refresh(t.Context())
		if len(p.snapshot()) != 0 {
			t.Fatal("truncated sample returned")
		}
	}
	body.Store(plexPollBody(strings.Replace(video, "transcode", "copy", 1)))
	p.refresh(t.Context())
	if p.snapshot()[reader].Decision != "copy" {
		t.Fatal("copy decision lost")
	}
}

func TestDashboardPlexDuplicateMembers(t *testing.T) {
	var body atomic.Value
	_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body.Load().(string)) })
	valid := plexPollBody(strings.Replace(plexPollVideo, `"viewOffset":`, `"guid":"private","Guid":[{"id":"private"}],"viewOffset":`, 1))
	for _, tc := range []struct{ name, key, earlier string }{
		{"container", `"MediaContainer":`, `"MediaContainer":{"size":2},`},
		{"metadata", `"Metadata":`, `"METADATA":[{},{}],`},
		{"media", `"Media":`, `"media":[{"Part":[{"file":"/media/a/movie.mkv"}]}],`},
		{"part", `"Part":`, `"Part":[{"file":"/media/a/movie.mkv"}],`},
		{"file", `"file":`, `"file":"/other/file.mkv",`},
		{"file case", `"file":`, `"FiLE":"/other/file.mkv",`},
		{"file escape", `"file":`, `"f\u0069le":"/other/file.mkv",`},
		{"player", `"Player":`, `"player":{"title":"Other TV"},`},
		{"state unicode fold", `"state":`, `"\u017ftate":"stopped",`},
		{"unrelated exact", `"guid":`, `"guid":"other",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body.Store(valid)
			p.refresh(t.Context())
			if len(p.snapshot()) != 1 {
				t.Fatal("valid Plex keys rejected")
			}
			body.Store(strings.Replace(valid, tc.key, tc.earlier+tc.key, 1))
			p.refresh(t.Context())
			if len(p.snapshot()) != 0 {
				t.Fatal("duplicate key allowed a projection")
			}
		})
	}
}

func TestDashboardPlexJSONDepth(t *testing.T) {
	var body atomic.Value
	_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body.Load().(string)) })
	for _, depth := range []int{32, 33} {
		extra := strings.Repeat("[", depth-1) + "0" + strings.Repeat("]", depth-1)
		body.Store(`{"extra":` + extra + "," + plexPollBody(plexPollVideo)[1:])
		p.refresh(t.Context())
		if (len(p.snapshot()) == 1) != (depth == 32) {
			t.Fatalf("incorrect limit at depth %d", depth)
		}
	}
}

func TestDashboardPlexStream(t *testing.T) {
	for _, tc := range []struct{ name, raw, decision, stream string }{
		{"legacy", "null", "directplay", ""},
		{"invalid group", "[]", "directplay", ""},
		{"audio only", `{"videoDecision":"copy","audioDecision":"transcode","speed":1.23456,"throttled":false}`, "transcode", "[2,3,0,1.235,false]"},
		{"burn", `{"videoDecision":"transcode","audioDecision":"copy","subtitleDecision":"burn","speed":0,"throttled":true}`, "transcode", "[3,2,4,0,true]"},
		{"remux", `{"videoDecision":"copy","audioDecision":"copy"}`, "copy", "[2,2,0,null,null]"},
		{"direct", `{"videoDecision":"directplay","audioDecision":"directplay","subtitleDecision":"copy","speed":1000}`, "directplay", "[1,1,2,1000,null]"},
		{"subtitle only", `{"subtitleDecision":"transcode","key":"private","Track":{"file":"private"}}`, "directplay", "[0,0,3,null,null]"},
		{"partial", `{"audioDecision":{},"videoDecision":"copy","speed":1e999,"throttled":0}`, "copy", "[2,0,0,null,null]"},
		{"malformed", `{"videoDecision":"burn","audioDecision":"private","subtitleDecision":true,"speed":"0","throttled":"false"}`, "directplay", ""},
		{"missing", `{"subtitleDecision":"private","throttled":null,"speed":null}`, "directplay", ""},
		{"zero exponent", `{"speed":0e5}`, "directplay", "[0,0,0,0,null]"},
		{"underflow", `{"speed":1e-500}`, "directplay", ""},
		{"small", `{"speed":0.0001,"throttled":false}`, "directplay", "[0,0,0,null,false]"},
		{"negative", `{"speed":-1}`, "directplay", ""},
		{"large", `{"speed":1000.0001}`, "directplay", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var video dashboardPlexVideo
			raw := strings.Replace(plexPollVideo, `"User":{"title":"private"}`, `"TranscodeSession":`+tc.raw, 1)
			if err := json.Unmarshal([]byte(raw), &video); err != nil {
				t.Fatal(err)
			}
			got, ok := video.project()
			data, err := json.Marshal(got)
			var fields map[string]json.RawMessage
			if !ok || err != nil || json.Unmarshal(data, &fields) != nil || strings.Contains(string(data), "private") {
				t.Fatal("invalid or unsafe stream projection")
			}
			if got.Decision != tc.decision || string(fields["stream"]) != tc.stream {
				t.Errorf("decision %q, stream %s, want %q and %s", got.Decision, fields["stream"], tc.decision, tc.stream)
			}
		})
	}
}

func TestDashboardPlexStreamAmbiguity(t *testing.T) {
	var body atomic.Value
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	})
	video := func(fields string) string {
		return strings.Replace(plexPollVideo, "{", `{"TranscodeSession":{`+fields+"},", 1)
	}
	first := video(`"videoDecision":"copy","audioDecision":"transcode"`)
	second := video(`"subtitleDecision":"burn","speed":2`)
	body.Store(plexPollBody(first, second))
	p.refresh(t.Context())
	if len(p.snapshot()) != 0 {
		t.Fatal("different stream decisions disambiguated a shared file")
	}
	for _, fields := range []string{
		`"speed":0,"Speed":2`, `"throttled":true,"THROTTLED":false`,
		`"subtitleDecision":"burn","\u017fubtitleDecision":"copy"`,
		`"videoDecision":"copy","VIDEODECISION":"transcode"`,
		`"audioDecision":"copy","audioDecision":"copy"`,
	} {
		body.Store(plexPollBody(video(fields)))
		p.refresh(t.Context())
		if len(p.snapshot()) != 0 {
			t.Fatal("duplicated stream field admitted")
		}
	}
	body.Store(plexPollBody(first))
	p.refresh(t.Context())
	before, err := json.Marshal(p.snapshot()[(*open)[0]])
	if err != nil || !strings.Contains(string(before), `"stream":[2,3,0,null,null]`) {
		t.Fatal("missing conversion")
	}
	t.Setenv(plexPollEnv, "")
	if len(p.snapshot()) != 0 {
		t.Fatal("conversion survived opt-out")
	}
}
