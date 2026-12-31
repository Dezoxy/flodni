package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
)

const dashboardTestHash = "ab1234cd567890123456789012345678ef4321ba"

func setupDashboardPlayback(t *testing.T) {
	t.Helper()
	useFreshReadPath(t)
	resetSessionState(t)
	resetSwarmSnapshot(t)
	newTestApp(t)
}

func dashboardRows(t *testing.T, total int, visible bool) []any {
	t.Helper()
	routes := apiauth.NewRegistrar()
	routes.Handle("/api/dashboard/v1", handleDashboard)
	req := httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil)
	opts := []apiauth.Option{apiauth.WithPattern(routes.Pattern)}
	if visible {
		fx := authtest.New(t)
		opts = append(opts, apiauth.WithTokens(fx.Tokens))
		req.Header.Set("Authorization", "Bearer "+fx.Token["read"])
	} else {
		// An authorization header on an open listener is not authenticated.
		req.Header.Set("Authorization", "Bearer ignored")
	}
	rec := httptest.NewRecorder()
	apiauth.Middleware("", nil, routes, opts...).ServeHTTP(rec, req)
	var got map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("dashboard response: HTTP %d", rec.Code)
	}
	rows, ok := got["sessions"].([]any)
	if !ok || got["sessions_visible"] != visible || got["open_sessions"] != float64(total) {
		t.Fatalf("unexpected dashboard session visibility, list or total: %v", got)
	}
	return rows
}

func TestDashboardPlayback(t *testing.T) {
	setupDashboardPlayback(t)
	if rows := dashboardRows(t, 0, true); len(rows) != 0 {
		t.Fatalf("idle sessions = %v", rows)
	}
	withAheadSources(t, aheadPieces(true, true, false), func(_ string, off, _ int64) int64 { return max(200-off, 0) })
	path := "/private/folder/" + library.EpisodeFilename("Téli Fény (2024)", 3, 5, dashboardTestHash[:8])
	s := openAheadSession(path, 2000, 1, 20, time.Minute)
	s.hash = dashboardTestHash
	s.lastEnd.Store(30)
	s.lastDelivery = deliveredRange{off: 20, end: 30, at: time.Now().UnixNano()}
	s.reads.Store(3)
	s.bytesRead.Store(10)
	s.firstDataAt.Store(s.openedAt.Load() + int64(21*time.Millisecond))
	s.failedReads.Store(1)
	s.stallCount.Store(2)
	s.seekStalls.Store(1)
	s.maxStallMS.Store(78)
	s.confirmed.Store(true)
	app.activePumps.Store(path, &NativePumpState{playerOff: 30})
	t.Cleanup(func() { app.activePumps.Delete(path) })
	fake := &fakeSwarm{open: []swarmObservation{
		{Hash: s.hash, SwarmSignal: torr.SwarmSignal{Peers: 7, SeedersKnown: true, Seeders: 3, RateBps: 10.7}},
		{Hash: "unrelated", SwarmSignal: torr.SwarmSignal{Peers: 33, RateBps: 48}},
	}}
	refreshSwarmSnapshot(fake.list)
	before := time.Now()
	got := dashboardRows(t, 1, true)[0].(map[string]any)
	checkDashboardSeconds(t, got["session_age_seconds"], time.Unix(0, s.openedAt.Load()), before, time.Now())
	want := map[string]any{
		"title": "Téli Fény (2024) S03E05", "source": "torrent",
		"size_bytes": float64(2000), "bytes_served": float64(10), "first_byte_ms": float64(21),
		"reads": float64(3), "failed_reads": float64(1), "stalls": float64(2),
		"stalls_after_seek": float64(1), "max_stall_ms": float64(78),
		"confirmed": true, "session_age_seconds": got["session_age_seconds"],
		"ahead_bytes": float64(170), "player_offset": float64(30), "pump_offset": float64(0),
		"frontier_offset":  float64(150),
		"last_read_offset": float64(20), "last_read_end": float64(30),
		"peers": float64(7), "seeders": float64(3), "rate_bps": float64(10),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("playback fields = %v, want %v", got, want)
	}
	stale := *swarmSnapshot.Load()
	stale.observedAt = time.Now().Add(-46 * time.Second)
	swarmSnapshot.Store(&stale)
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	if row["peers"] != nil || row["seeders"] != nil || row["rate_bps"] != nil || fake.calls != 1 {
		t.Fatalf("stale swarm data reused or refreshed: %v", row)
	}
}

func TestDashboardPlaybackPumpOffset(t *testing.T) {
	setupDashboardPlayback(t)
	const path = "/private/film.mkv"
	s := openAheadSession(path, 2000, 0, -1, time.Minute)
	s.hash = dashboardTestHash
	pump := &NativePumpState{}
	app.activePumps.Store(path, pump)
	t.Cleanup(func() { app.activePumps.Delete(path) })
	for _, offset := range []int64{1400, 2000, -1, 2001} {
		pump.pumpOff.Store(offset)
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		got, present := row["pump_offset"]
		valid := offset >= 0 && offset <= s.size
		if row["player_offset"] != float64(0) || present != valid || present && got != float64(offset) {
			t.Errorf("pump at %d: pump_offset = %v, player_offset = %v", offset, got, row["player_offset"])
		}
	}
}

func TestDashboardCachedAhead(t *testing.T) {
	fe, h, f := rollingPlayback(t)
	h.openID = 7
	s := openAheadSession(h.path, h.size, h.fileID, -1, time.Minute)
	s.hash = h.hash
	withAheadSources(t, nil, raCache.CoveredRun)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart+4096, gapStart+8192)
	raCache.Put(h.path, gapStart, gapStart+4095, make([]byte, 4096))
	serveBufferRead(t, h, gapStart)
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	if row["cached_ahead_bytes"] != float64(4096-50) || row["ahead_bytes"] != nil || row["frontier_offset"] != nil ||
		row["last_read_end"] != float64(gapStart+50) || f.reads != 0 {
		t.Fatalf("expected contiguous cache metadata after successful delivery: %v", row)
	}
	engineQuiet(t, fe)
	raw, err := json.Marshal(openSessionViews(time.Now()))
	if err != nil || strings.Contains(string(raw), "cached_ahead_bytes") {
		t.Fatalf("dashboard evidence escaped into session views: %s (%v)", raw, err)
	}
	withAheadSources(t, aheadPieces(false), raCache.CoveredRun)
	row = dashboardRows(t, 1, true)[0].(map[string]any)
	if _, ok := row["cached_ahead_bytes"]; ok || row["ahead_bytes"] != float64(8192-50) || row["frontier_offset"] == nil {
		t.Fatalf("piece map should retain the existing measurement: %v", row)
	}
}

func TestDashboardCachedAheadSeparatePrefixes(t *testing.T) {
	_, h, f := rollingPlayback(t)
	h.openID = 7
	s := openAheadSession(h.path, h.size, h.fileID, -1, time.Minute)
	s.hash = h.hash
	serveBufferRead(t, h, gapStart)
	start := gapStart + 50
	key := rollingKey(h.path, h.ram)
	raCache.Put(h.path, start, start+4095, make([]byte, 4096))
	withAheadSources(t, nil, func(path string, off, limit int64) int64 {
		run := raCache.CoveredRun(path, off, limit)
		if off == start {
			// Remove RAM before the SSD suffix appears without changing
			// file identity. The two ranges never coexisted.
			if dropped, _ := raCache.Drop(path, start, start+4096); dropped != 1 || h.ram.Generation() != key.Generation {
				t.Fatal("expected RAM eviction within the same generation")
			}
			f.Offer(key, start+4096, start+8192)
		}
		return run
	})
	check := func(want float64) {
		t.Helper()
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		if row["cached_ahead_bytes"] != want || f.reads != 0 {
			t.Fatalf("cached prefix = %v, want %v with no payload reads", row["cached_ahead_bytes"], want)
		}
	}
	check(4096)
	withAheadSources(t, nil, raCache.CoveredRun)
	f.Offer(key, start, start+8192)
	check(8192) // SSD alone
	raCache.Put(h.path, start, start+4095, make([]byte, 4096))
	check(8192) // Both cover the next byte. SSD covers more.
}

func TestDashboardCachedAheadBounds(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		size, end, run, want int64
	}{
		{"partial", 500, 50, 37, 37},
		{"no coverage", 500, 50, 0, 0},
		{"file end", 500, 50, 700, 450},
		{"scan cap", 3 * gb, 50, 2 * gb, aheadScanCap},
		{"EOF", 500, 500, 700, 0},
		{"empty delivery", 500, 0, 700, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDashboardPlayback(t)
			h := engineHandle("/test/ruler.mkv", tc.size)
			h.openID = 1
			installRollingFixture(t, h)
			s := openAheadSession(h.path, h.size, h.fileID, 0, time.Minute)
			s.hash = h.hash
			s.lastDelivery = deliveredRange{openID: h.openID, end: tc.end, at: time.Now().UnixNano()}
			withAheadSources(t, nil, func(_ string, off, limit int64) int64 {
				if off != tc.end || limit != tc.end+min(aheadScanCap, tc.size-tc.end) {
					t.Fatalf("wrong scan bounds [%d,%d)", off, limit)
				}
				return min(tc.run, limit-off)
			})
			row := dashboardRows(t, 1, true)[0].(map[string]any)
			got, present := row["cached_ahead_bytes"]
			if present != (tc.want > 0) || present && got != float64(tc.want) {
				t.Fatalf("invalid cache lower bound: %v", row)
			}
		})
	}
}

func TestDashboardCachedAheadIdentity(t *testing.T) {
	for _, change := range []string{"hash", "file", "size", "reopen", "retired", "replacement during scan", "no delivery"} {
		t.Run(change, func(t *testing.T) {
			_, h, _ := rollingPlayback(t)
			h.openID = 7
			s := openAheadSession(h.path, h.size, h.fileID, 0, time.Minute)
			s.hash = h.hash
			s.lastDelivery = deliveredRange{openID: h.openID, end: 50, at: time.Now().UnixNano()}
			switch change {
			case "hash":
				s.hash = dashboardTestHash
			case "file":
				s.fileIndex++
			case "size":
				s.size++
			case "reopen":
				s.lastDelivery.openID++
			case "retired":
				raCache.Retire(h.path)
			case "no delivery":
				s.lastDelivery.at = 0
			}
			withAheadSources(t, nil, func(path string, off, limit int64) int64 {
				if change == "replacement during scan" {
					raCache.Retire(path)
				}
				return 17
			})
			if row := dashboardRows(t, 1, true)[0].(map[string]any); row["cached_ahead_bytes"] != nil {
				t.Fatalf("attributed unrelated cached bytes: %v", row)
			}
		})
	}
}

func TestDashboardSessionLimitBeforePieceLookup(t *testing.T) {
	setupDashboardPlayback(t)
	prev := sessionFilePieces
	t.Cleanup(func() { sessionFilePieces = prev })
	calls := 0
	sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap { calls++; return nil }
	for i := 1; i <= 65; i++ {
		s := openAheadSession(fmt.Sprintf("/private/%d.mkv", i), 2000, 1, 10, time.Minute)
		s.lastDelivery = deliveredRange{off: 0, end: 10, at: time.Now().UnixNano()}
		if i >= 64 {
			calls = 0
			if rows := dashboardRows(t, i, true); len(rows) != 64 || calls != 64 {
				t.Fatalf("for %d sessions got %d rows and %d piece lookups", i, len(rows), calls)
			}
		}
	}
	calls = 0
	if rows := dashboardRows(t, 65, false); len(rows) != 0 || calls != 0 {
		t.Fatalf("open control listener exposed %d rows and made %d lookups", len(rows), calls)
	}
}

func TestDashboardPlaybackUnknown(t *testing.T) {
	setupDashboardPlayback(t)
	s := openAheadSession("/private/opaque.mkv", 2000, 0, -1, time.Minute)
	s.hash = ""
	for _, hasHash := range []bool{false, true} {
		source := "unknown"
		if hasHash {
			s.hash = dashboardTestHash
			source = "torrent"
		}
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		if row["source"] != source || row["title"] != "Hidden title" || row["confirmed"] != false {
			t.Fatalf("unexpected identity: %v", row)
		}
		if _, ok := row["pump_offset"]; ok {
			t.Error("pump_offset present without a pump")
		}
		for _, k := range []string{"ahead_bytes", "player_offset", "last_read_offset", "frontier_offset",
			"first_byte_ms", "peers", "seeders", "rate_bps"} {
			if v, ok := row[k]; !ok || v != nil {
				t.Errorf("unknown %s = %v (present %t)", k, v, ok)
			}
		}
	}
	fake := &fakeSwarm{open: []swarmObservation{{Hash: s.hash}}}
	refreshSwarmSnapshot(fake.list)
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	if row["peers"] != float64(0) || row["seeders"] != nil || row["rate_bps"] != float64(0) {
		t.Errorf("zero peers and rate with unknown seeders: %v", row)
	}
}

func TestDashboardPlaybackTitle(t *testing.T) {
	setupDashboardPlayback(t)
	movie := library.BuildMovieFilename(library.MovieName{
		Title: "Paper Moons", ReleaseDate: "2025-01-03", ReleaseTitle: "4K HDR Atmos REMUX", Is4K: true, Hash: dashboardTestHash,
	})
	for _, tc := range []struct{ file, want string }{
		{movie, "Paper Moons 2025"},
		{"Winter_Sky_S01E02_ab1234cd.mkv", "Winter Sky S01E02"},
		{"No Match_S01E02_11111111.mkv", "Hidden title"},
		{"Winter_Sky_S01E02_ab1234cd.mkv.backup", "Hidden title"},
		{"ab1234cd_1080p_ef4321ba.mkv", "Hidden title"},
		{"Secret_Token_1234_S01E02_ab1234cd.mkv", "Hidden title"},
		{"API_Key_example_S01E02_ab1234cd.mkv", "Hidden title"},
		{"Series_tmdb_12345_S01E02_ab1234cd.mkv", "Hidden title"},
		{"Alias_tt1234567_S01E02_ab1234cd.mkv", "Hidden title"},
		{"____1080p_ef4321ba.mkv", "Hidden title"},
		{"Device_192.0.2.34_S01E02_ab1234cd.mkv", "Hidden title"},
		{"http:example.test_S01E02_ab1234cd.mkv", "Hidden title"},
		{"private\\owner_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tracker.example_S01E02_ab1234cd.mkv", "Hidden title"},
		{"abc123456789xyz_S01E02_ab1234cd.mkv", "Hidden title"},
		{"abcd1234-dead-beef-cafe-abcdef123456_S01E02_ab1234cd.mkv", "Hidden title"},
		{"My\u202ename_S01E02_ab1234cd.mkv", "Hidden title"},
		{strings.Repeat("ő", 77) + "_S01E02_ab1234cd.mkv", "Hidden title"},
		{strings.Repeat("ő", 76) + "z_S01E02_ab1234cd.mkv", strings.Repeat("ő", 76) + "z S01E02"},
	} {
		path := "/never/emit/" + tc.file
		s := openAheadSession(path, 2000, 0, -1, time.Minute)
		s.hash = dashboardTestHash
		row := dashboardRows(t, 1, true)[0].(map[string]any)
		if got := row["title"]; got != tc.want {
			t.Errorf("%q: title %v, want %q", tc.file, got, tc.want)
		}
		sessions.Delete(path)
	}
}
