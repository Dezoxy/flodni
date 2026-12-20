package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
)

const playerEnv = "FLODNI_DASHBOARD_PLAYER_LABELS"

func playerSetup(t *testing.T) (string, *PlaybackState) {
	t.Helper()
	setupDashboardPlayback(t)
	path, _ := playedEnv(t)
	value, _ := app.playbackRegistry.Load(path)
	ps := value.(*PlaybackState)
	ps.Hash = dashboardTestHash
	session, _ := sessions.Load(path)
	session.(*TTFFSession).hash = dashboardTestHash
	return path, ps
}

func postPlayer(t *testing.T, payload string, auth bool) {
	t.Helper()
	postPlayerBody(t, strings.NewReader(payload), auth)
}

func postPlayerBody(t *testing.T, body io.Reader, auth bool) {
	t.Helper()
	routes := apiauth.NewRegistrar()
	routes.Handle("/plex/webhook", handlePlexWebhook)
	req := httptest.NewRequest(http.MethodPost, "/plex/webhook", body)
	req.Header.Set("Content-Type", "application/json")
	opts := []apiauth.Option{apiauth.WithPattern(routes.Pattern)}
	if auth {
		fx := authtest.New(t)
		opts = append(opts, apiauth.WithTokens(fx.Tokens))
		req.Header.Set("Authorization", "Bearer "+fx.Token["webhook"])
	} else {
		req.Header.Set("Authorization", "Bearer ignored")
	}
	rec := httptest.NewRecorder()
	apiauth.Middleware("", nil, routes, opts...).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook: HTTP %d", rec.Code)
	}
}

func playerEvent(event, name string) string {
	return fmt.Sprintf(`{"Player":{"title":%q,"address":"private.example"},`, name) + evPayload(event)[1:]
}

func checkPlayer(t *testing.T, want string) {
	t.Helper()
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	got, present := row["player_label"]
	if present != (want != "") || present && got != want {
		t.Fatalf("player_label = %v (present %t), want %q", got, present, want)
	}
}

func TestDashboardPlayerLabel(t *testing.T) {
	path, ps := playerSetup(t)
	event := playerEvent("media.play", "Front TV")
	t.Setenv(playerEnv, "1")
	confirmPlayByHand(dashboardTestHash, 4)
	checkPlayer(t, "")
	for _, opt := range []string{"", "true", "0"} {
		t.Setenv(playerEnv, opt)
		postPlayer(t, event, true)
		checkPlayer(t, "")
	}
	t.Setenv(playerEnv, "1")
	checkPlayer(t, "")
	postPlayer(t, event, false)
	checkPlayer(t, "")
	postPlayer(t, event, true)
	checkPlayer(t, "Front TV")
	if len(dashboardRows(t, 1, false)) != 0 {
		t.Fatal("open listener disclosed a row")
	}
	if data, err := json.Marshal(openSessionViews(ttffNow())); err != nil || bytes.Contains(data, []byte("Front TV")) {
		t.Fatal("player label in general session data or serialization failure")
	}
	postPlayer(t, playerEvent("media.resume", "Hátsó TV"), true)
	checkPlayer(t, "Hátsó TV")
	postPlayer(t, evPayload("media.resume"), true)
	checkPlayer(t, "")
	postPlayer(t, event, true)
	postPlayer(t, evPayload("media.stop"), true)
	checkPlayer(t, "")
	postPlayer(t, event, true)
	postPlayer(t, event, false)
	checkPlayer(t, "")
	postPlayer(t, event, true)
	ttffRegister(path, 1<<30, ps.Hash, 4, false, false)
	checkPlayer(t, "")
	postPlayer(t, event, true)
	checkPlayer(t, "Front TV")
	session, _ := sessions.Load(path)
	session.(*TTFFSession).closeSession()
	ttffRegister(path, 1<<30, ps.Hash, 4, false, false)
	checkPlayer(t, "")
}

func TestDashboardPlayerEvidence(t *testing.T) {
	path, ps := playerSetup(t)
	t.Setenv(playerEnv, "1")
	event := playerEvent("media.play", "Living Room")
	postPlayer(t, event, true)
	checkPlayer(t, "Living Room")
	other := "/other/" + filepath.Base(path)
	app.playbackRegistry.Store(other, &PlaybackState{Path: other})
	checkPlayer(t, "")
	postPlayer(t, event, true)
	app.playbackRegistry.Delete(other)
	checkPlayer(t, "")
	ps.ImdbID = "tt0000001"
	for _, weak := range []string{
		`{"Player":{"title":"TV"},` + pmPayload("media.resume", "unmatched.mkv", ps.ImdbID)[1:],
		strings.Replace(event, filepath.Base(path), "missing.mkv", 1),
		strings.Replace(event, `"Part":[`, `"Part":[{"file":"another.mkv"},`, 1),
		strings.Replace(event, `"title":"Living Room"`, `"title":[]`, 1),
		strings.Replace(event, `"Player":{`, `"Player":false,"Ignored":{`, 1),
	} {
		postPlayer(t, event, true)
		checkPlayer(t, "Living Room")
		postPlayer(t, weak, true)
		checkPlayer(t, "")
		if !ps.GetStatus() {
			t.Fatal("optional player data interfered with confirmation")
		}
	}
}

func TestDashboardPlayerPrivacy(t *testing.T) {
	playerSetup(t)
	t.Setenv(playerEnv, "1")
	app.controlToken = "SyntheticControl"
	gc().Plex.Token = "SyntheticPlex"
	for _, name := range []string{
		"TV SyntheticControl", "SyntheticPlex Player", "Token1234", "Password123", "---",
		"Device.local", "10.0.0.1", "10 0 0 1", "fe80::a", "/secret/path", `x\y`,
		"HTTPS", "https://private.example", "Bearer credential", "token", "abcde123",
		dashboardTestHash, "Api Key", "player\nRoom", "   ", strings.Repeat("É", 32) + "a",
	} {
		postPlayer(t, playerEvent("media.play", name), true)
		checkPlayer(t, "")
	}
	for _, n := range []int{4096, 4097} {
		const format = `{"title":"Room","extra":"%s"}`
		player := fmt.Sprintf(format, strings.Repeat("x", n-len(fmt.Sprintf(format, ""))))
		postPlayer(t, `{"Player":`+player+","+evPayload("media.play")[1:], true)
		if n == 4096 {
			checkPlayer(t, "Room")
		} else {
			checkPlayer(t, "")
		}
	}
	name := strings.Repeat("É", 32)
	postPlayer(t, playerEvent("media.play", name), true)
	checkPlayer(t, name)
}

func TestDashboardPlayerDebug(t *testing.T) {
	playerSetup(t)
	var log bytes.Buffer
	prev := logger
	logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { logger = prev })
	name := "Private Title"
	postPlayer(t, playerEvent("media.play", name), true)
	postPlayer(t, `{"Player":{"title":"PrivateMarker"},"x":`, true)
	if !strings.Contains(log.String(), "payload_bytes=") {
		t.Error("missing safe webhook size diagnostic")
	}
	for _, marker := range []string{"PrivateMarker", "private.example", name} {
		if strings.Contains(log.String(), marker) {
			t.Error("player data in webhook logs")
		}
	}
}

func TestDashboardPlayerPathMap(t *testing.T) {
	setupDashboardPlayback(t)
	t.Setenv(playerEnv, "1")
	root := t.TempDir()
	pmLink(t, root, pmLibFile, pmStub)
	ps := pathMapEnv(t, map[string]string{"/series": filepath.Join(root, "series")})
	ps.Hash = dashboardTestHash
	ttffRegister(pmStub, 1<<30, dashboardTestHash, 2, false, false)
	play := pmPayload("media.play", pmLibFile, "")
	postPlayer(t, `{"Player":{"title":"Kitchen TV"},`+play[1:], true)
	checkPlayer(t, "Kitchen TV")
}

func TestDashboardPlayerExpiry(t *testing.T) {
	path, ps := playerSetup(t)
	t.Setenv(playerEnv, "1")
	before := time.Now()
	postPlayer(t, playerEvent("media.play", "Office TV"), true)
	checkPlayer(t, "Office TV")
	val, _ := sessions.Load(path)
	s := val.(*TTFFSession)
	// Model an exact expiry boundary without sleeping or changing playback.
	s.player.at = time.Now().Add(-30 * time.Minute)
	checkPlayer(t, "")
	if s.player.owner != nil || s.player.name != "" {
		t.Fatal("expired player retained after dashboard read")
	}
	postPlayer(t, playerEvent("media.resume", "Office TV"), true)
	s.expirePlayer(s.player.at.Add(30 * time.Minute))
	if s.player.owner != nil || s.player.name != "" {
		t.Fatal("idle dashboard retained expired player")
	}
	postPlayer(t, evPayload("media.stop"), true)
	s.setPlayer(before, ps, "Delayed TV")
	checkPlayer(t, "")
	postPlayer(t, playerEvent("media.play", "New TV"), true)
	s.closeSession()
	if s.player.owner != nil || s.player.name != "" {
		t.Fatal("closed session retained player")
	}
}

func TestDashboardPlayerCloseRace(t *testing.T) {
	path, ps := playerSetup(t)
	t.Setenv(playerEnv, "1")
	postPlayer(t, playerEvent("media.play", "TV"), true)
	val, _ := sessions.Load(path)
	s := val.(*TTFFSession)
	_, views := dashboardSessions(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			s.setPlayer(time.Now(), ps, "TV")
			s.expirePlayer(time.Now())
			_ = dashboardPlayback(views, nil)
		}
	}()
	s.closeSession()
	ttffRegister(path, 1<<30, ps.Hash, 4, false, false)
	postPlayer(t, playerEvent("media.play", "New TV"), true)
	<-done
	if dashboardPlayback(views, nil)[0].PlayerLabel != "" {
		t.Fatal("old row borrowed a new session's label")
	}
	checkPlayer(t, "New TV")
}

func TestDashboardPlayerAmbiguousParts(t *testing.T) {
	path, _ := playerSetup(t)
	t.Setenv(playerEnv, "1")
	first := playerEvent("media.play", "Front TV")
	second := strings.Replace(first, filepath.Base(path), "second.mkv", 1)
	other := "/tv/second.mkv"
	app.playbackRegistry.Store(other, &PlaybackState{Path: other, Hash: dashboardTestHash})
	ttffRegister(other, 1<<30, dashboardTestHash, 5, false, false)
	postPlayer(t, first, true)
	postPlayer(t, second, true)
	for _, raw := range dashboardRows(t, 2, true) {
		if raw.(map[string]any)["player_label"] != "Front TV" {
			t.Fatal("expected a label on each exact match")
		}
	}
	postPlayer(t, strings.Replace(first, `"Part":[`, `"Part":[{"file":"second.mkv"},`, 1), true)
	for _, raw := range dashboardRows(t, 2, true) {
		if _, ok := raw.(map[string]any)["player_label"]; ok {
			t.Fatal("ambiguous multi-part event retained a candidate label")
		}
	}
}

// Complete a later play after the stop arrived but before it is parsed.
type delayedPlayerBody struct {
	io.Reader
	before func()
}

func (b *delayedPlayerBody) Read(dst []byte) (int, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}
	return b.Reader.Read(dst)
}

func TestDashboardPlayerDelayedStop(t *testing.T) {
	path, ps := playerSetup(t)
	t.Setenv(playerEnv, "1")
	postPlayerBody(t, &delayedPlayerBody{
		Reader: strings.NewReader(evPayload("media.stop")),
		before: func() {
			postPlayer(t, playerEvent("media.play", "TV"), true)
			checkPlayer(t, "TV")
		},
	}, true)
	if ps.GetStatus() {
		t.Fatal("delayed stop did not apply")
	}
	checkPlayer(t, "")
	v, _ := sessions.Load(path)
	if v.(*TTFFSession).player.owner != nil {
		t.Fatal("effective stop retained owner")
	}
}

func TestDashboardPlayerCurrentOwner(t *testing.T) {
	path, ps := playerSetup(t)
	t.Setenv(playerEnv, "1")
	postPlayer(t, playerEvent("media.play", "TV"), true)
	_, views := dashboardSessions(true)
	owners := dashboardPlayerOwners(views)
	replacement := &PlaybackState{Path: path, Hash: ps.Hash}
	app.playbackRegistry.Store(path, replacement)
	postPlayer(t, playerEvent("media.play", "New TV"), true)
	if dashboardPlayerName(views[0], owners) != "" {
		t.Fatal("stale owner snapshot displayed replacement")
	}
	checkPlayer(t, "New TV")
	replacement.mu.Lock()
	busy := dashboardPlayerName(views[0], dashboardPlayerOwners(views))
	replacement.mu.Unlock()
	if busy != "" {
		t.Fatal("busy owner should suppress the label")
	}
	checkPlayer(t, "New TV")
	replacement.mu.Lock()
	replacement.IsStopped = true
	replacement.mu.Unlock()
	checkPlayer(t, "")
	replacement.mu.Lock()
	replacement.IsStopped, replacement.IsHealthy = false, false
	replacement.mu.Unlock()
	checkPlayer(t, "")
}

func TestDashboardPlayerColdReopen(t *testing.T) {
	for _, scenario := range []string{"summary", "sweep", "delayed play"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv(playerEnv, "1")
			resetSessionState(t)
			node, engine := useColdScan(t, true, 2)
			oldStates := fileStates
			fileStates = newFileStateIndex(nil, 90)
			t.Cleanup(func() { fileStates = oldStates })
			h := openColdScan(t, node)
			readColdScan(t, h, 0, 4096)
			wakes, demand := engine.wakeCount(), engine.demand.Load()
			event := func(label string) string {
				return fmt.Sprintf(`{"event":"media.play","Player":{"title":%q},"Metadata":{"librarySectionType":"show",`+
					`"parentIndex":1,"index":5228,"Media":[{"Part":[{"file":%q}]}]}}`, label, h.path)
			}
			reopen := func() { openColdScan(t, node) } // no read on the second handle
			if scenario == "delayed play" {
				postPlayerBody(t, &delayedPlayerBody{Reader: strings.NewReader(event("Old TV")), before: reopen}, true)
			} else {
				postPlayer(t, event("Old TV"), true)
				checkPlayer(t, "Old TV")
				reopen()
			}
			v, _ := sessions.Load(h.path)
			session := v.(*TTFFSession)
			switch scenario {
			case "summary":
				checkPlayer(t, "")
			case "sweep":
				session.expirePlayer(time.Now())
			}
			if p := &session.player; p.owner != nil || p.name != "" {
				t.Fatal("retained a label predating the cold reopen")
			}
			checkPlayer(t, "")
			postPlayer(t, event("New TV"), true)
			checkPlayer(t, "New TV")
			if engine.wakeCount() != wakes || engine.demand.Load() != demand {
				t.Fatal("open-only cold handle touched the engine")
			}
		})
	}
}
