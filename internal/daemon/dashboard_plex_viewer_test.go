package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"
)

const viewerEnv = "FLODNI_DASHBOARD_PLEX_VIEWERS"

func viewerVideo(user string) string {
	return strings.Replace(plexPollVideo, `"User":{"title":"private"}`, `"User":`+user, 1)
}

func TestDashboardPlexViewerOptIn(t *testing.T) {
	var body atomic.Value
	const user = `{"title":"Éva_2","id":12345,"thumb":"private","email":"private@example.test"}`
	body.Store(plexPollBody(viewerVideo(user)))
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/library/metadata/42" {
			_, _ = io.WriteString(w, plexPollBody(strings.Replace(plexLibraryItem, "{", `{"User":{"title":"Other"},`, 1)))
			return
		}
		_, _ = io.WriteString(w, body.Load().(string))
	})
	reader := (*open)[0]
	check := func(label, player, decision string) {
		t.Helper()
		data, err := json.Marshal(p.snapshot()[reader])
		var got map[string]any
		if err != nil || json.Unmarshal(data, &got) != nil || got["decision"] != decision ||
			strings.Contains(string(data), "private") || strings.Contains(string(data), "12345") {
			t.Fatal("lost playback or disclosed private fields")
		}
		for field, want := range map[string]string{"viewer_label": label, "player_label": player} {
			if v, ok := got[field]; ok != (want != "") || ok && v != want {
				t.Errorf("unexpected %s, expected present = %t", field, want != "")
			}
		}
	}
	for _, opt := range []string{"", "true", "0", "01"} {
		t.Setenv(viewerEnv, opt)
		p.refresh(t.Context())
		t.Setenv(viewerEnv, "1")
		check("", "Front TV", "directplay") // enabling later cannot reveal an older name
	}
	t.Setenv(playerEnv, "")
	p.refresh(t.Context())
	check("Éva_2", "", "directplay")
	t.Setenv(viewerEnv, "")
	check("", "", "directplay")
	t.Setenv(viewerEnv, "1")
	t.Setenv(plexPollEnv, "")
	if len(p.snapshot()) != 0 {
		t.Fatal("viewer opt-in enabled Plex sessions")
	}
	t.Setenv(plexPollEnv, "1")
	for _, decision := range []string{"copy", "transcode"} {
		video := strings.Replace(plexMissingFile, "{", `{"User":`+user+",", 1)
		video = strings.ReplaceAll(video, "copy", decision)
		body.Store(plexPollBody(video))
		// Metadata may resolve the file, but cannot supply a user.
		p.refresh(t.Context())
		check("Éva_2", "", decision)
	}
	if len(p.snapshotAt(time.Now().Add(2*dashboardPlexInterval))) != 0 {
		t.Fatal("stale playback retained a viewer")
	}
	(*open)[0].ID++
	if len(p.snapshot()) != 0 {
		t.Fatal("viewer crossed a reopen")
	}
}

func TestDashboardPlexViewerPrivacy(t *testing.T) {
	var body atomic.Value
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	})
	t.Setenv(viewerEnv, "1")
	app.controlToken = "Control_Test"
	check := func(user, want string) {
		t.Helper()
		body.Store(plexPollBody(viewerVideo(user)))
		p.refresh(t.Context())
		data, err := json.Marshal(p.snapshot()[(*open)[0]])
		var got map[string]any
		if err != nil || json.Unmarshal(data, &got) != nil || got["state"] != "paused" {
			t.Fatal("optional viewer metadata invalidated playback")
		}
		if v, ok := got["viewer_label"]; ok != (want != "") || ok && v != want {
			t.Fatal("wrong viewer screening")
		}
	}
	short := "fl_" + strings.Repeat("X_-3", 10) + "yz"
	check(`{"title":"`+short+`"}`, short)
	for _, name := range []string{
		short + "A", "Room" + short + "ATV",
		"", " Room", "Room ", "Room\nTV", "Room\u202eTV", "Room@domain.test", "foo/bar", `a\b`, "192.0.2.1",
		"12345", "deadbeef", dashboardTestHash, "Api_Key", "MySecret", "Room_fixture", "Control_Test", strings.Repeat("É", 32) + "a",
	} {
		user, _ := json.Marshal(map[string]string{"title": name})
		check(string(user), "")
	}
	for _, user := range []string{`null`, `[]`, `"Room"`, `{"title":42}`, `{"name":"Room","id":7}`} {
		check(user, "")
	}
	check(`{"title":"`+strings.Repeat("É", 32)+`"}`, strings.Repeat("É", 32))
	valid := viewerVideo(`{"title":"Guest"}`)
	for _, invalid := range []string{
		plexPollBody(valid, valid),
		plexPollBody(strings.Replace(valid, `"User":`, `"USER":{},"User":`, 1)),
		plexPollBody(strings.Replace(valid, `"title":"Guest"`, `"TITLE":"Guest","title":"Other"`, 1)),
	} {
		body.Store(invalid)
		p.refresh(t.Context())
		if len(p.snapshot()) != 0 {
			t.Error("ambiguous response retained a match")
		}
	}
}

func TestDashboardPlexViewerSharedTorrent(t *testing.T) {
	setupDashboardPlayback(t)
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, plexPollBody(viewerVideo(`{"title":"Éva_2"}`)))
	})
	prev := processDashboardPlex.Swap(p)
	t.Cleanup(func() { processDashboardPlex.Store(prev) })
	t.Setenv(viewerEnv, "1")
	const path = "/source/a/movie.mkv"
	(*open)[0].row = dashboardPlexRow{path: path, hash: dashboardTestHash}
	first := openAheadSession(path, 2000, 1, -1, time.Minute)
	first.hash = dashboardTestHash
	fake := &fakeSwarm{open: []swarmObservation{{Hash: first.hash, SwarmSignal: torr.SwarmSignal{RateBps: 1024}}}}
	refreshSwarmSnapshot(fake.list)
	p.refresh(t.Context())
	check := func(count int, label, shared bool) {
		t.Helper()
		row := dashboardRows(t, count, true)[0].(map[string]any)
		plex := row["plex"].(map[string]any)
		_, named := plex["viewer_label"]
		value, marked := plex["torrent_shared"]
		if label != named || shared != marked || marked && value != true || row["rate_bps"] != float64(1024) {
			t.Error("incorrect viewer, sharing marker or swarm rate")
		}
	}
	check(1, true, false)
	second := openAheadSession("/source/a/other.mkv", 2000, 2, -1, time.Second)
	second.hash = testHash
	check(2, true, false)
	second.hash = strings.ToUpper(dashboardTestHash)
	check(2, true, true)
	// A partial page can prove sharing, but cannot prove exclusivity.
	_, views := dashboardSessions(true)
	for visible := 1; visible <= 2; visible++ {
		rows := dashboardPlayback(views[:visible], swarmSnapshot.Load())
		dashboardPlexRows(true).applyTorrents(dashboardSessionLimit+1, views[:visible], rows)
		if rows[0].Plex.TorrentShared != (visible == 2) || (rows[0].RateBps != nil) != (visible == 2) {
			t.Error("unsafe rate attribution on a partial page")
		}
	}
	if len(dashboardRows(t, 2, false)) != 0 {
		t.Fatal("viewer data exposed without authentication")
	}
	if data, err := json.Marshal(openSessionViews(time.Now())); err != nil || strings.Contains(string(data), "Éva_2") {
		t.Fatal("viewer escaped into the general session API")
	}
	t.Setenv(viewerEnv, "")
	check(2, false, false)
}
