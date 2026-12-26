package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
	"flodni/internal/gostorm/torr"
)

func TestDashboardEngineAuth(t *testing.T) {
	setupDashboardPlayback(t)
	prev := processEngineHealth
	processEngineHealth = new(engineHealthSampler)
	t.Cleanup(func() { processEngineHealth = prev })
	routes := apiauth.NewRegistrar()
	routes.Handle("/api/dashboard/v1", handleDashboard)
	fx := authtest.New(t)
	handler := apiauth.Middleware("", nil, routes, apiauth.WithTokens(fx.Tokens), apiauth.WithPattern(routes.Pattern))
	read := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil)
		req.Header.Set("Authorization", "Bearer "+fx.Token["read"])
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var got map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatal("dashboard read failed")
		}
		return got
	}
	if _, ok := read()["engine_health"]; ok {
		t.Fatal("missing startup snapshot should omit the extension")
	}
	raCache.Put("/private/test", 0, 4095, make([]byte, 4096))
	current := readEngineHealth()
	current.Fetch["retry_total"] = 91
	current.DataSlot = engineWaits(torr.WaitStats{Waiters: 2, Counts: [3]int64{3, 4, 5}, Nanos: [3]int64{2500000, 2800000, 4000000}})
	processEngineHealth.observe(time.Now(), current, &engineMinute{})
	if _, ok := getDashboard(t)["engine_health"]; ok {
		t.Fatal("unauthenticated dashboard disclosed engine details")
	}
	got, ok := read()["engine_health"].(map[string]any)
	if !ok || len(got) != 6 {
		t.Fatalf("unexpected engine snapshot: %v", got)
	}
	mem, fetch := got["memory"].(map[string]any), got["fetch"].(map[string]any)
	if len(mem) != 19 || mem["readahead_payload_bytes"] != 4096.0 || mem["readahead_active_bytes"] != 4096.0 ||
		mem["readahead_buffer_bytes"].(float64) < 4096 || mem["readahead_budget_bytes"] != float64(gc().ReadAheadBudget) ||
		len(fetch) != 5 || fetch["retry_total"] != 91.0 {
		t.Fatalf("expected sampled gauges only: %v", got)
	}
	want := map[string]any{"waiters": 2.0, "acquired_total": 3.0, "cancelled_total": 4.0, "timeout_total": 5.0, "wait_ms_total": 9.0}
	if !reflect.DeepEqual(got["data_slot"], want) || len(got["wake_lifecycle"].(map[string]any)) != 5 {
		t.Fatalf("wait counters: %v", got)
	}
}

func TestDashboardEngineReaders(t *testing.T) {
	s, h, ps := bufferFixture(t)
	serveBufferRead(t, h, 0)
	now := time.Now()
	s.openedAt.Store(now.Add(-time.Minute).UnixNano())
	check := func(active, gaps int64, ahead *int64) {
		t.Helper()
		got := readEngineReaders(now)
		if got.active == nil || *got.active != active || got.gaps == nil || *got.gaps != gaps || !reflect.DeepEqual(got.ahead, ahead) {
			t.Fatalf("readers %+v, want %d active, %d gaps and %v ahead", got, active, gaps, ahead)
		}
	}
	check(1, 1, new(int64(0)))
	s.openedAt.Store(now.Add(-time.Minute + time.Nanosecond).UnixNano())
	check(1, 1, nil)
	s.openedAt.Store(now.Add(-time.Minute).UnixNano())
	withAheadSources(t, aheadPieces(true, true, false), func(string, int64, int64) int64 { return 0 })
	check(1, 1, new(int64(100)))
	ps.IsStopped = true
	check(0, 0, nil)
	ps.IsStopped = false
	now = now.Add(primaryActiveWindow() + time.Second)
	check(0, 0, nil)
	for i := range dashboardSessionLimit {
		openAheadSession(fmt.Sprintf("/%d", i), 100, 1, -1, time.Minute)
	}
	if got := readEngineReaders(now); got != (engineReaders{}) {
		t.Fatal("reported a partial census")
	}
}

func TestDashboardEngineHistory(t *testing.T) {
	setupDashboardPlayback(t)
	current := readEngineHealth()
	var s engineHealthSampler
	start := time.Now()
	observe := func(age time.Duration, attempts, published int64) {
		s.observe(start.Add(age), current, &engineMinute{attempts: attempts, published: published})
	}
	observe(0, 10, 7)
	observe(61500*time.Millisecond, 13, 9)
	observe(3*time.Minute, 16, 11)
	observe(4*time.Minute, 0, 0)
	now := start.Add(4*time.Minute + time.Second)
	got := s.snapshot(now)
	b, err := json.Marshal(got.History)
	const want = "[[241000,null,null,null,null,null,null],[179500,61500,null,null,null,3,2],[61000,null,null,null,null,null,null],[1000,null,null,null,null,null,null]]"
	if err != nil || string(b) != want || got.AgeMS != 1000 {
		t.Fatalf("history = %s, age %d, %v", b, got.AgeMS, err)
	}
	latest := start.Add(4 * time.Minute)
	if s.snapshot(latest.Add(-1)) != nil || s.snapshot(latest.Add(45*time.Second)) == nil || s.snapshot(latest.Add(45*time.Second+1)) != nil {
		t.Fatal("staleness boundary")
	}
	for i := 5; i <= 70; i++ {
		observe(time.Duration(i)*time.Minute, int64(i), int64(i))
	}
	now = start.Add(70 * time.Minute)
	if rows := s.snapshot(now).History; len(rows) != 60 || *rows[0][0] != 59*60000 || *rows[59][0] != 0 {
		t.Fatal("unbounded or misordered minute history")
	}
	s.observe(now.Add(time.Hour), current, nil)
	if rows := s.snapshot(now.Add(time.Hour)).History; rows == nil || len(rows) != 0 {
		t.Fatal("points survived the hour")
	}
}

func TestDashboardEngineLifecycle(t *testing.T) {
	setupDashboardPlayback(t)
	// Exercise startup with a non-default pool size before the first sample.
	cfg := *gc()
	cfg.ReadAheadBudget = 8 * cfg.ReadAheadBase
	globalConfig.Store(&cfg)
	raCache.AnchorPoolToConfig()
	synctest.Test(t, func(t *testing.T) {
		var s engineHealthSampler
		stop, done := make(chan struct{}), make(chan struct{})
		go func() { defer close(done); s.run(stop) }()
		synctest.Wait()
		if got := s.snapshot(time.Now()); got == nil || len(got.History) != 1 {
			t.Fatal("no baseline")
		}
		time.Sleep(45 * time.Second)
		synctest.Wait()
		if got := s.snapshot(time.Now()); got.AgeMS != 0 || len(got.History) != 1 {
			t.Fatal("gauge cadence")
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if got := s.snapshot(time.Now()); len(got.History) != 2 || *got.History[1][1] != 60000 {
			t.Fatal("history cadence")
		}
		close(stop)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("sampler ignored shutdown")
		}
	})
}

func TestDashboardEngineConcurrent(t *testing.T) {
	setupDashboardPlayback(t)
	current := readEngineHealth()
	var s engineHealthSampler
	var wg sync.WaitGroup
	now := time.Now()
	wg.Go(func() {
		for i := range 100 {
			s.observe(now.Add(time.Duration(i)*time.Minute), current, &engineMinute{})
		}
	})
	wg.Go(func() {
		for i := range 100 {
			_, _ = json.Marshal(s.snapshot(now.Add(time.Duration(i) * time.Minute)))
		}
	})
	wg.Wait()
}

func TestDashboardEngineUnsafeGauges(t *testing.T) {
	setupDashboardPlayback(t)
	var sampler engineHealthSampler
	for i, value := range []int64{1<<53 - 1, 1 << 53, -1} {
		sample := readEngineHealth()
		sample.Fetch["retry_total"] = value
		now := time.Now().Add(time.Duration(i) * time.Second)
		sampler.observe(now, sample, nil)
		if got := sampler.snapshot(now); (got == nil) != (i != 0) {
			t.Fatalf("unsafe gauge %d, got %+v", value, got)
		}
	}
}

func fullEngineHealth(t *testing.T) *dashboardEngineHealth {
	t.Helper()
	useTestGlobals(t)
	const high = 1<<53 - 1
	out := readEngineHealth()
	for _, gauges := range []map[string]int64{out.Memory, out.Fetch, out.DataSlot, out.WakeLifecycle} {
		for key := range gauges {
			gauges[key] = high
		}
	}
	out.AgeMS = 45000
	out.Memory["piece_pressure"] = 1
	for range 60 {
		out.History = append(out.History, [7]*int64{new(int64(3599999)), new(int64(90000)), new(int64(dashboardSessionLimit)), new(aheadScanCap), new(int64(dashboardSessionLimit)), new(int64(high)), new(int64(high))})
	}
	data, err := json.Marshal(out)
	if err != nil || len(data)+len(`,"engine_health":`) > 8<<10 {
		t.Fatalf("engine extension size %d, %v", len(data), err)
	}
	t.Logf("%d bytes for engine_health including its key", len(data)+len(`,"engine_health":`))
	return out
}

func TestDashboardEngineReaderEvidence(t *testing.T) {
	_, h, _ := bufferFixture(t)
	serveBufferRead(t, h, 0)
	now := time.Now()
	checkMissing := func(t *testing.T) {
		t.Helper()
		if got := readEngineReaders(now); got != (engineReaders{}) {
			t.Fatalf("partial or unavailable reader evidence reported as measured: %+v", got)
		}
	}
	t.Run("unknown pieces", func(t *testing.T) {
		withAheadSources(t, nil, func(string, int64, int64) int64 { return 0 })
		checkMissing(t)
	})
	t.Run("no Plex observation", func(t *testing.T) {
		t.Setenv(plexPollEnv, "1")
		checkMissing(t)
	})
	t.Run("oversized handle registry", func(t *testing.T) {
		for range 2 * dashboardSessionLimit {
			registerHandle(t, &MkvHandle{})
		}
		checkMissing(t)
	})
	t.Run("oversized pending registry", func(t *testing.T) {
		for range 2*dashboardSessionLimit + 1 {
			at := new(time.Time)
			fuseReadsInFlight.Store(at, struct{}{})
			t.Cleanup(func() { fuseReadsInFlight.Delete(at) })
		}
		checkMissing(t)
	})
}

func TestDashboardEngineWaitOverflow(t *testing.T) {
	setupDashboardPlayback(t)
	current := readEngineHealth()
	current.WakeLifecycle = engineWaits(torr.WaitStats{Nanos: [3]int64{-1, 0, 0}})
	var s engineHealthSampler
	now := time.Now()
	s.observe(now, current, nil)
	if s.snapshot(now) != nil {
		t.Fatal("invalid duration published")
	}
}

func TestDashboardEngineMixedCoverage(t *testing.T) {
	_, h, _ := bufferFixture(t)
	serveBufferRead(t, h, 0)
	// A second confirmed reader has delivered bytes but no usable piece map.
	other := openAheadSession("/test/other.mkv", 500, 0, 50, 2*time.Minute)
	liveAheadReader(t, other, nil)
	now := time.Now()
	if got := readEngineReaders(now); got != (engineReaders{}) {
		t.Fatalf("one measured reader hid an unknown reader: %+v", got)
	}
	for _, end := range []int64{other.size, 50} {
		other.lastDelivery.end = end
		if end < other.size {
			other.lastDelivery.at = now.Add(-primaryActiveWindow() - time.Second).UnixNano()
		}
		got := readEngineReaders(now)
		if got.active == nil || *got.active != 1 || got.gaps == nil || *got.gaps != 1 || got.ahead == nil || *got.ahead != 0 {
			t.Fatalf("EOF or idle reader suppressed valid coverage: %+v", got)
		}
	}
}

func TestDashboardEngineFreshPlexCensus(t *testing.T) {
	_, h, _ := bufferFixture(t)
	serveBufferRead(t, h, 0)
	t.Setenv(plexPollEnv, "1")
	p := installPlexJoin(t, "/test")
	now := time.Now()
	reader := p.open()[0]
	p.latest.Store(&dashboardPlexSample{at: now, config: gc(), observed: map[dashboardPlexOpen]bool{reader: true}, rows: map[dashboardPlexOpen]dashboardPlexPlayback{reader: {State: "playing"}}})
	if got := readEngineReaders(now); got.active == nil || *got.active != 1 {
		t.Fatal("missing initial live reader")
	}
	t.Run("oversize", func(t *testing.T) {
		for i := range dashboardSessionLimit {
			registerHandle(t, &MkvHandle{path: fmt.Sprintf("/test/%d.mkv", i), openID: uint64(i + 2), openedAt: now})
		}
		if got := readEngineReaders(now); got != (engineReaders{}) {
			t.Fatal("oversized census looked idle")
		}
	})
	t.Run("unmappable", func(t *testing.T) {
		registerHandle(t, &MkvHandle{path: "/outside/file.mkv", openID: 2, openedAt: now})
		if got := readEngineReaders(now); got != (engineReaders{}) {
			t.Fatal("unmappable census looked idle")
		}
	})
	if got := readEngineReaders(now.Add(2 * dashboardPlexInterval)); got != (engineReaders{}) {
		t.Fatal("stale playback evidence with a live handle looked idle")
	}
	h.released.Store(true)
	idle := func(t *testing.T, at time.Time) {
		t.Helper()
		if got := readEngineReaders(at); got.active == nil || *got.active != 0 || got.gaps == nil || *got.gaps != 0 || got.ahead != nil {
			t.Fatalf("complete empty census must be idle: %+v", got)
		}
	}
	t.Run("released scan bound", func(t *testing.T) {
		for range 2*dashboardSessionLimit - 1 {
			released := &MkvHandle{}
			released.released.Store(true)
			registerHandle(t, released)
		}
		idle(t, now)
		extra := &MkvHandle{}
		extra.released.Store(true)
		registerHandle(t, extra)
		if got := readEngineReaders(now); got != (engineReaders{}) {
			t.Fatal("incomplete scan of released handles looked idle")
		}
		if p.snapshotAt(now) == nil {
			t.Fatal("sampler limit changed ordinary Plex matching")
		}
	})
	t.Run("stale poll", func(t *testing.T) { idle(t, now.Add(2*dashboardPlexInterval)) })
	p.refresh(t.Context())
	if p.latest.Load() != nil {
		t.Fatal("poll retained stale evidence")
	}
	idle(t, now)
	h.released.Store(false)
	if got := readEngineReaders(now); got != (engineReaders{}) {
		t.Fatal("missing Plex evidence with a live handle looked idle")
	}
}

func TestDashboardEnginePlexGenerations(t *testing.T) {
	_, h, _ := bufferFixture(t)
	var paused atomic.Bool
	plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
		video := plexPollVideo
		if !paused.Load() {
			video = strings.Replace(video, "paused", "playing", 1)
		}
		_, _ = io.WriteString(w, plexPollBody(video))
	})
	serveBufferRead(t, h, 0)
	p := installPlexJoin(t, "/test")
	p.refresh(t.Context())
	expect := func(t *testing.T, active int64) {
		t.Helper()
		got := readEngineReaders(time.Now())
		if active == -1 {
			if got != (engineReaders{}) {
				t.Fatalf("new generation yielded partial evidence: %+v", got)
			}
			return
		}
		if got.active == nil || *got.active != active || got.gaps == nil || *got.gaps != active ||
			(active == 0) != (got.ahead == nil) {
			t.Fatalf("expected %d measured readers and gaps, got %+v", active, got)
		}
	}
	expect(t, 1)
	t.Run("new until observed then unmatched", func(t *testing.T) {
		scanner := &MkvHandle{path: "/test/scanner.mkv", openID: 2, openHash: h.openHash, openedAt: time.Now()}
		registerHandle(t, scanner)
		expect(t, -1)
		if len(p.snapshot()) != 1 {
			t.Fatal("new unrelated handle suppressed ordinary Plex match")
		}
		checkBufferWarnings(t, true)
		p.refresh(t.Context())
		expect(t, 1)
	})
	t.Run("generation changed between walks", func(t *testing.T) {
		paused.Store(true)
		defer paused.Store(false)
		p.refresh(t.Context())
		expect(t, 0)
		original := p.openWithin
		defer func() { p.openWithin = original }()
		p.openWithin = func(limit int) []dashboardPlexOpen {
			open := original(limit)
			registerHandle(t, &MkvHandle{path: "/test/new.mkv", openID: 3, openHash: h.openHash, openedAt: time.Now()})
			return open
		}
		expect(t, -1)
	})
	h.released.Store(true)
	reopened := readHandle(h.path, h.size)
	reopened.openID, reopened.openHash, reopened.openedAt = 4, h.openHash, time.Now()
	registerHandle(t, reopened)
	serveBufferRead(t, reopened, 0)
	expect(t, -1)
	p.refresh(t.Context())
	expect(t, 1)
	paused.Store(true)
	p.refresh(t.Context())
	expect(t, 0)
}
