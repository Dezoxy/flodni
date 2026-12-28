package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/apiauth/authtest"
)

func installPlexJoin(t *testing.T, source string) *dashboardPlexPoller {
	t.Helper()
	p := newDashboardPlexSource(source, "/virtual")
	if p == nil {
		t.Fatal("enabled poller not installed")
	}
	prev := processDashboardPlex.Swap(p)
	t.Cleanup(func() {
		processDashboardPlex.Store(prev)
		p.client.CloseIdleConnections()
	})
	return p
}

func checkPlexJoin(t *testing.T, total int, matched bool) map[string]any {
	t.Helper()
	rows := dashboardRows(t, total, true)
	if len(rows) == 0 {
		t.Fatal("missing rows")
	}
	for _, r := range rows {
		row := r.(map[string]any)
		plex, ok := row["plex"].(map[string]any)
		if ok != matched || row["file_playback"] != nil || row["confirmed"] != matched {
			t.Fatal("wrong playback association")
		}
		if matched && (plex["state"] != "paused" || plex["client"] != "Plex Web" ||
			plex["position_ms"] != float64(0) || plex["duration_ms"] != float64(60000) ||
			plex["decision"] != "directplay" || plex["resolution"] != "4k" ||
			plex["audio_codec"] != "aac" || plex["video_codec"] != "hevc") {
			t.Fatal("missing projected Plex measurements")
		}
	}
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private", "fixture", "movie.mkv", testHash, "/media", "/virtual", "opened_at", "session_id"} {
		if strings.Contains(string(body), secret) {
			t.Fatal("private field escaped the projection")
		}
	}
	return rows[0].(map[string]any)
}

func TestDashboardPlexJoinTorrent(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(map[bool]string{true: "cold", false: "normal"}[cold], func(t *testing.T) {
			node, _ := useColdScan(t, cold, 2)
			resetSessionState(t)
			resetSwarmSnapshot(t)
			video := strings.Replace(plexPollVideo, "/media/a/movie.mkv", "/media/"+filepath.Base(node.vMeta.Path), 1)
			video = strings.Replace(video, "{", `{"title":"Alternate",`, 1)
			var requests atomic.Int32
			initial := *gc()
			cfg, _, _ := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = io.WriteString(w, plexPollBody(video))
			})
			initial.Plex, initial.PlexPathMap, initial.FuseMountPath = cfg.Plex, cfg.PlexPathMap, cfg.FuseMountPath
			initial.PumpOnOpen = false
			globalConfig.Store(&initial)
			source := filepath.Dir(node.vMeta.Path)
			p := installPlexJoin(t, source)
			first := openColdScan(t, node)
			readColdScan(t, first, 0, 4096)
			session := sessionForRead(first.path)
			if session == nil || session.bytesRead.Load() == 0 {
				t.Fatal("no retained read evidence")
			}
			p.refresh(t.Context())
			row := checkPlexJoin(t, 1, true)
			if row["title"] != "Example Show S01E5228" || row["plex"].(map[string]any)["player_label"] != "Front TV" ||
				session.confirmed.Load() || playbackConfirmed(first.path) {
				t.Fatal("overrode a safe title, lost the opt-in label or changed control state")
			}
			t.Setenv(playerEnv, "")
			if checkPlexJoin(t, 1, true)["plex"].(map[string]any)["player_label"] != nil {
				t.Fatal("label despite separate opt-out")
			}
			if len(dashboardRows(t, 1, false)) != 0 || requests.Load() != 1 {
				t.Fatal("viewer leaked rows or polled Plex")
			}
			second := openColdScan(t, node)
			checkPlexJoin(t, 1, false)
			p.refresh(t.Context())
			shared := dashboardRows(t, 1, true)[0].(map[string]any)
			if len(p.open()) != 2 || len(p.snapshot()) != 0 || requests.Load() != 2 ||
				shared["file_playback"] == nil || shared["plex"] != nil || shared["confirmed"] != true ||
				shared["title"] != "Example Show S01E5228" || session.confirmed.Load() || playbackConfirmed(first.path) {
				t.Fatal("expected display-only file playback on the shared TTFF session")
			}
			if first.Release(t.Context()) != 0 {
				t.Fatal("release failed")
			}
			checkPlexJoin(t, 1, false)
			if second.Release(t.Context()) != 0 {
				t.Fatal("release failed")
			}
			checkPlexJoin(t, 1, false)
			reopened := openColdScan(t, node)
			if sessionForRead(first.path) != session || first.openID == 0 || reopened.openID == first.openID {
				t.Fatal("reopen did not retain TTFF and change the handle generation")
			}
			checkPlexJoin(t, 1, false)
			p.refresh(t.Context())
			checkPlexJoin(t, 1, true)
			stale := *p.latest.Load()
			stale.at = time.Now().Add(-2 * dashboardPlexInterval)
			p.latest.Store(&stale)
			checkPlexJoin(t, 1, false)
		})
	}
}

func TestDashboardPlexJoinUsenet(t *testing.T) {
	setupDashboardPlayback(t)
	var body atomic.Value
	var requests atomic.Int32
	plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, body.Load().(string))
	})
	node, _ := newSequentialUsenetVideo(t)
	node.path = "usenet/private/movie.mkv"
	t.Setenv(viewerEnv, "1")
	video := strings.Replace(viewerVideo(`{"title":"Guest_2"}`), "/media/a/movie.mkv", "/media/"+node.path, 1)
	setTitle := func(title string) {
		body.Store(plexPollBody(strings.Replace(video, "{", `{"title":"`+title+`",`, 1)))
	}
	setTitle("Sample Movie")
	first := openSequentialUsenet(t, node)
	readSequentialUsenet(t, node, first, 0, 1, 1)
	t.Setenv(plexPollEnv, "")
	if newDashboardPlexSource("/source", "/virtual") != nil {
		t.Fatal("poller installed by default")
	}
	checkPlexJoin(t, 1, false)
	t.Setenv(plexPollEnv, "1")
	p := installPlexJoin(t, "/source")
	p.refresh(t.Context())
	if row := checkPlexJoin(t, 1, true); row["title"] != "Sample Movie" || row["source"] != "usenet" ||
		row["player_label"] != nil || row["plex"].(map[string]any)["player_label"] != "Front TV" {
		t.Fatal("wrong Usenet metadata or label scope")
	}
	if plex := checkPlexJoin(t, 1, true)["plex"].(map[string]any); plex["viewer_label"] != "Guest_2" || plex["torrent_shared"] != nil {
		t.Fatal("incorrect Usenet viewer or torrent marker")
	}
	if len(dashboardRows(t, 1, false)) != 0 || requests.Load() != 1 {
		t.Fatal("unauthenticated rows or viewer request to Plex")
	}
	second := openSequentialUsenet(t, node)
	checkPlexJoin(t, 2, false)
	if first.Release(t.Context()) != 0 {
		t.Fatal("release failed")
	}
	checkPlexJoin(t, 1, false)
	if second.Release(t.Context()) != 0 {
		t.Fatal("release failed")
	}
	openSequentialUsenet(t, node)
	checkPlexJoin(t, 1, false)
	app.controlToken = "controlvalue"
	for _, title := range []string{"/media/private", "example.mkv", "123456789", "deadbeef", "key fixture", "controlvalue", "token", strings.Repeat("X ", 81)} {
		setTitle(title)
		p.refresh(t.Context())
		if checkPlexJoin(t, 1, true)["title"] != "Hidden title" {
			t.Fatal("unsafe title passed")
		}
	}
	t.Setenv(plexPollEnv, "0")
	checkPlexJoin(t, 1, false)
}

func TestDashboardPlexJoinOverflow(t *testing.T) {
	setupDashboardPlayback(t)
	plexPollSetup(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	p := installPlexJoin(t, "/source")
	h := &MkvHandle{path: "/source/a/movie.mkv", openID: 1, openedAt: time.Now(), openHash: testHash}
	app.activeHandles.Store(h, true)
	defer app.activeHandles.Delete(h)
	for range dashboardSessionLimit - 1 {
		s := openUsenetSession("usenet/duplicate/movie.mkv", 1)
		defer s.release()
	}
	if len(p.uniqueOpens()) != 1 {
		t.Fatal("complete census rejected")
	}
	extra := openUsenetSession("usenet/other/movie.mkv", 1)
	defer extra.release()
	if p.poll(t.Context()) != nil || len(p.uniqueOpens()) != 0 {
		t.Fatal("truncated mixed-source census")
	}
	h.released.Store(true)
	if len(p.uniqueOpens()) != 1 {
		t.Fatal("released handle counted while leaving registry")
	}
}

func TestDashboardPlexJoinUnmappable(t *testing.T) {
	setupDashboardPlayback(t)
	plexPollSetup(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	p := installPlexJoin(t, "/source")
	s := openUsenetSession("usenet/other/movie.mkv", 1)
	defer s.release()
	for _, path := range []string{"/source-other/movie.mkv", "/source/a/../movie.mkv", "/source"} {
		h := &MkvHandle{path: path, openID: 1, openedAt: time.Now(), openHash: testHash}
		app.activeHandles.Store(h, true)
		if len(p.uniqueOpens()) != 0 {
			t.Error("partially mapped census allowed")
		}
		app.activeHandles.Delete(h)
	}
}

func TestDashboardPlexJoinShutdown(t *testing.T) {
	setupDashboardPlayback(t)
	requested := make(chan struct{})
	plexPollSetup(t, func(_ http.ResponseWriter, r *http.Request) {
		close(requested)
		<-r.Context().Done()
	})
	s := openUsenetSession("usenet/other/movie.mkv", 1)
	defer s.release()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runDashboardPlex("/source", "/virtual", stop)
	}()
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Error("poller did not start")
	}
	close(stop)
	select {
	case <-done:
		if processDashboardPlex.Load() != nil {
			t.Fatal("poller still registered")
		}
	case <-time.After(time.Second):
		t.Fatal("background stop did not cancel poll")
	}
}

func TestDashboardPlexFilePlayback(t *testing.T) {
	setupDashboardPlayback(t)
	var body atomic.Value
	var calls atomic.Int32
	cfg, _, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/base/status/sessions" {
			t.Error("unexpected request for grouped playback")
		}
		_, _ = io.WriteString(w, body.Load().(string))
	})
	t.Setenv(viewerEnv, "1")
	t.Setenv(artworkEnv, "1")
	app.auth = authtest.New(t).Tokens
	p := installPlexJoin(t, "/source")
	s, first := qualityTorrent("/source/a/movie.mkv")
	first.openID, first.openedAt = 1, time.Now().Add(-time.Minute)
	second := &MkvHandle{path: s.path, openHash: s.hash, openID: 2, openedAt: time.Now()}
	registerHandle(t, second)
	video := strings.Replace(viewerVideo(`{"title":"Guest","email":"private@example.test"}`), "{",
		`{"title":"Sample Movie","ratingKey":"42","art":"/library/metadata/42/art/123",`, 1)
	body.Store(plexPollBody(video))
	p.refresh(t.Context())
	p.loadArtwork(t.Context(), time.Now())
	check := func(viewer, player any, title string) {
		t.Helper()
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		file, ok := row["file_playback"].(map[string]any)
		if !ok || row["confirmed"] != true || row["title"] != title || row["plex"] != nil ||
			file["state"] != "paused" || file["player_label"] != player || file["viewer_label"] != viewer ||
			file["client"] != "Plex Web" || file["duration_ms"] != float64(60000) || file["position_ms"] != float64(0) ||
			file["decision"] != "directplay" || file["artwork_key"] != nil {
			t.Fatalf("unexpected file projection: %v", row)
		}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{"private", "fixture", "movie.mkv", s.hash, "/library", "/media", "/virtual", "opened_at", "session_id"} {
			if strings.Contains(string(data), private) {
				t.Fatal("private metadata escaped the file projection")
			}
		}
	}
	check("Guest", "Front TV", "Sample Movie")
	if len(p.snapshot()) != 0 || s.confirmed.Load() || playbackConfirmed(s.path) ||
		len(dashboardRows(t, 1, false)) != 0 || calls.Load() != 1 || readEngineReaders(time.Now()) != (engineReaders{}) {
		t.Fatal("file observation escaped the display or made incomplete coverage look complete")
	}
	before := windowReaders(true)
	total, views := dashboardSessions(true)
	rows := dashboardPlayback(views, nil)
	dashboardPlexRows(true).applyTorrents(total, views, rows)
	if got := before.snapshot(1, rows, time.Now()); got == nil || got.Sessions[0] == nil || *got.Sessions[0] != [4]any{nil, nil, nil, 2} {
		t.Fatal("duplicate reads lost the unknown timing flags")
	}
	t.Setenv(viewerEnv, "")
	check(nil, "Front TV", "Sample Movie")
	t.Setenv(viewerEnv, "1")
	t.Setenv(playerEnv, "")
	check("Guest", nil, "Sample Movie")
	t.Setenv(playerEnv, "1")
	t.Setenv(plexPollEnv, "")
	checkPlexJoin(t, 1, false)
	t.Setenv(plexPollEnv, "1")
	unsafe := strings.NewReplacer("Guest", "name@example.test", "Front TV", "192.0.2.1", "Sample Movie", "key fixture").Replace(video)
	body.Store(plexPollBody(unsafe))
	p.refresh(t.Context())
	check(nil, nil, "Hidden title")
	body.Store(plexPollBody(video))
	p.refresh(t.Context())
	third := &MkvHandle{path: s.path, openHash: s.hash, openID: 3, openedAt: time.Now()}
	registerHandle(t, third)
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	check("Guest", "Front TV", "Sample Movie")
	second.released.Store(true)
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	check("Guest", "Front TV", "Sample Movie")
	third.openedAt = third.openedAt.Add(time.Nanosecond)
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	third.openID++
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	third.openHash = testHash
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	checkPlexJoin(t, 1, false)
	third.openHash = s.hash
	p.refresh(t.Context())
	check("Guest", "Front TV", "Sample Movie")
	reloaded := *cfg
	globalConfig.Store(&reloaded)
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	stale := *p.latest.Load()
	stale.at = time.Now().Add(-2 * dashboardPlexInterval)
	p.latest.Store(&stale)
	checkPlexJoin(t, 1, false)
	p.refresh(t.Context())
	body.Store("malformed")
	p.refresh(t.Context())
	checkPlexJoin(t, 1, false)

	// No single-handle observation was available, even after the matched
	// group closes and only an unrelated scanner remains in the census.
	_, scanner := qualityTorrent("/source/b/movie.mkv")
	scanner.openID, scanner.openedAt = 5, time.Now()
	body.Store(plexPollBody(video))
	p.refresh(t.Context())
	first.released.Store(true)
	third.released.Store(true)
	if readEngineReaders(time.Now()) != (engineReaders{}) {
		t.Fatal("file-only poll served as evidence for an unmatched scanner")
	}
}

func TestDashboardPlexFileAmbiguity(t *testing.T) {
	setupDashboardPlayback(t)
	var body atomic.Value
	cfg, _, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/status/sessions" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, body.Load().(string))
	})
	t.Setenv(viewerEnv, "1")
	root := t.TempDir()
	cfg.PlexPathMap["/library"] = root
	if err := os.Symlink("/media/a/movie.mkv", filepath.Join(root, "alias.mkv")); err != nil {
		t.Fatal(err)
	}
	p := installPlexJoin(t, "/source")
	s, first := qualityTorrent("/source/a/movie.mkv")
	first.openID, first.openedAt = 1, time.Now()
	registerHandle(t, &MkvHandle{path: s.path, openHash: s.hash, openID: 2, openedAt: time.Now()})
	_, other := qualityTorrent("/source/b/movie.mkv")
	other.openID, other.openedAt = 3, time.Now()
	healthy := strings.Replace(viewerVideo(`{"title":"Other"}`), "/media/a/", "/media/b/", 1)
	direct := strings.Replace(plexMissingFile, `"id":22`, `"id":22,"file":"/media/a/movie.mkv"`, 1)
	alias := strings.Replace(plexPollVideo, "/media/a/movie.mkv", "/library/alias.mkv", 1)
	for _, tc := range []struct {
		name   string
		want   bool
		videos []string
	}{
		{"one alias", true, []string{alias}},
		{"two sessions", false, []string{direct, plexPollVideo}},
		{"direct and alias", false, []string{direct, alias}},
		{"unresolved same IDs", false, []string{direct, plexMissingFile}},
		{"multiple media", false, []string{strings.Replace(direct, `"Media":[`, `"Media":[{},`, 1)}},
		{"multiple parts", false, []string{strings.Replace(direct, `"Part":[`, `"Part":[{},`, 1)}},
		{"stopped duplicate", false, []string{strings.Replace(plexPollVideo, "paused", "stopped", 1), direct}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body.Store(plexPollBody(append(tc.videos, healthy)...))
			p.refresh(t.Context())
			if len(p.snapshot()) != 1 {
				t.Fatal("lost unrelated single reader or selected a duplicate")
			}
			if tc.want && readEngineReaders(time.Now()) != (engineReaders{}) {
				t.Fatal("single reader masked incomplete coverage on the shared file")
			}
			rows := dashboardRows(t, 2, true)
			var single, grouped bool
			for _, value := range rows {
				row := value.(map[string]any)
				if plex, ok := row["plex"].(map[string]any); ok {
					single = plex["viewer_label"] == "Other" && row["file_playback"] == nil
				} else {
					grouped = (row["file_playback"] != nil) == tc.want && row["confirmed"] == tc.want
				}
			}
			if !single || !grouped {
				t.Fatal("file ambiguity affected the wrong row")
			}
		})
	}
}

func TestDashboardPlexWebhookFallback(t *testing.T) {
	path, ps := playerSetup(t)
	var body atomic.Value
	plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/status/sessions" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, body.Load().(string))
	})
	p := installPlexJoin(t, filepath.Dir(path))
	first := &MkvHandle{path: path, openHash: ps.Hash, openID: 1, openedAt: time.Now()}
	registerHandle(t, first)
	postPlayer(t, playerEvent("media.play", "Webhook TV"), true)
	checkPlayer(t, "Webhook TV")
	file := "/media/" + filepath.Base(path)
	video := strings.Replace(plexPollVideo, "/media/a/movie.mkv", file, 1)
	direct := strings.Replace(plexMissingFile, `"id":22`, `"id":22,"file":"`+file+`"`, 1)
	poll := func(videos ...string) {
		body.Store(plexPollBody(videos...))
		p.refresh(t.Context())
	}
	checkHidden := func(stage string, grouped bool) {
		t.Helper()
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		playback, ok := row["file_playback"].(map[string]any)
		if row["confirmed"] != true || row["player_label"] != nil || row["plex"] != nil ||
			ok != grouped || grouped && playback["player_label"] != "Front TV" {
			t.Errorf("%s: wrong display label or lost webhook confirmation", stage)
		}
	}
	poll(video, video)
	checkHidden("duplicate sessions", false)
	session := sessionForRead(path)
	session.bytesRead.Store(4096)
	first.released.Store(true)
	checkHidden("retained session after last close", false)
	first.released.Store(false)
	if p.snapshot() != nil || readEngineReaders(time.Now()) != (engineReaders{}) {
		t.Fatal("duplicate-session veto supplied reader evidence")
	}
	poll(strings.Replace(video, "paused", "stopped", 1), video)
	checkHidden("stopped session first", false)
	poll(direct, plexMissingFile)
	checkHidden("duplicate IDs", false)
	poll()
	checkPlayer(t, "Webhook TV")
	poll(video)
	// An open can arrive between the first reader census and the Plex join.
	total, views := dashboardSessions(true)
	rows := dashboardPlayback(views, nil)
	if rows[0].PlayerLabel != "Webhook TV" {
		t.Fatal("missing initial webhook label")
	}
	second := &MkvHandle{path: path, openHash: ps.Hash, openID: 2, openedAt: time.Now()}
	registerHandle(t, second)
	checkLateOpen := func(stage string) {
		t.Helper()
		display := []dashboardSession{rows[0]}
		dashboardPlexRows(true).applyTorrents(total, views, display)
		if display[0].PlayerLabel != "" || display[0].Plex != nil || display[0].FilePlayback != nil {
			t.Errorf("%s: late duplicate retained a named player", stage)
		}
	}
	checkLateOpen("fresh poll")
	checkHidden("between polls", false)
	poll(video)
	checkHidden("grouped playback", true)
	stale := *p.latest.Load()
	stale.at = time.Now().Add(-2 * dashboardPlexInterval)
	p.latest.Store(&stale)
	checkHidden("expired group", false)
	checkLateOpen("expired poll")
	poll(video, video)
	checkHidden("multiple opens and viewers", false)
	body.Store("malformed")
	p.refresh(t.Context())
	checkHidden("failed poll", false)
	checkLateOpen("missing poll")
	t.Setenv(plexPollEnv, "")
	checkPlayer(t, "Webhook TV")
	t.Setenv(plexPollEnv, "1")
	second.released.Store(true)
	checkPlayer(t, "Webhook TV")
	for i := range dashboardSessionLimit {
		registerHandle(t, &MkvHandle{path: path, openHash: ps.Hash, openID: uint64(i + 3), openedAt: time.Now()})
	}
	checkHidden("incomplete reader census", false)
	checkLateOpen("incomplete reader census")
	t.Setenv(plexPollEnv, "")
	checkPlayer(t, "Webhook TV")
}
