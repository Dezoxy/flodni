package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
		if ok != matched || row["confirmed"] != matched {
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
			if len(p.open()) != 2 || p.poll(t.Context()) != nil || requests.Load() != 1 {
				t.Fatal("shared TTFF session hid duplicate handles")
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
