package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/apiauth/authtest"
	"flodni/internal/atomicfile"
	"flodni/internal/gostorm/native"
)

var historyEpoch = time.Date(2026, 12, 1, 0, 3, 10, 0, time.UTC)

func historyNow() time.Time { return historyEpoch }

func TestDashboardPlaybackHistory(t *testing.T) {
	setupDashboardPlayback(t)
	routes := apiauth.NewRegistrar()
	routes.Handle("/api/dashboard/v1", handleDashboard)
	fx := authtest.New(t)
	handler := apiauth.Middleware("", nil, routes, apiauth.WithTokens(fx.Tokens), apiauth.WithPattern(routes.Pattern))
	var timing string
	read := func() string {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil)
		req.Header.Set("Authorization", "Bearer "+fx.Token["read"])
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		var data map[string]json.RawMessage
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &data) != nil {
			t.Fatal("dashboard read failed")
		}
		timing = string(data["playback_failure_timing"])
		return string(data["playback_history"])
	}
	if read() != "" || timing != "" {
		t.Fatal("history present without sampler")
	}
	h := startPlaybackHistory(t.TempDir(), "v2026.12.3", historyNow, atomicfile.WriteFileAt)
	defer h.close()
	old := processPlaybackHistory.Swap(h)
	defer processPlaybackHistory.Store(old)
	if got := read(); got != `{"schema":1,"today":"2026-12-01","degraded":false,"truncated":false,"daily":[],"incidents":[]}` {
		t.Fatalf("empty snapshot %s", got)
	}
	for _, event := range []playHistoryEvent{
		{outcome: "failed_start", failures: 2},
		{outcome: "interrupted", failures: 1, eligible: true, stalls: 2, stallMS: 710},
		{outcome: "served", failures: 1, eligible: true, timing: &playFailureTiming{Phase: "early", RecoveryMS: new(int64)}},
		{outcome: "short", eligible: true, stalls: 1, stallMS: 100},
		{outcome: "served", eligible: true},
		{outcome: "short"},
	} {
		h.record(event)
	}
	if _, ok := getDashboard(t)["playback_failure_timing"]; ok {
		t.Fatal("open listener disclosed timing")
	}
	if _, ok := getDashboard(t)["playback_history"]; ok {
		t.Fatal("open listener disclosed history")
	}
	const want = `{"schema":1,"today":"2026-12-01","degraded":false,"truncated":false,"daily":[["2026-12-01","v2026.12.3",6,1,1,2,2,1,4,2,4,3,810]],"incidents":[["2026-12-01T00:03Z","v2026.12.3","failed_start",2,null,null],["2026-12-01T00:03Z","v2026.12.3","interrupted",1,2,710],["2026-12-01T00:03Z","v2026.12.3","served",1,0,0],["2026-12-01T00:03Z","v2026.12.3","short",0,1,100]]}`
	if got := read(); got != want {
		t.Fatalf("unexpected wire format %s", got)
	}
	if timing != `{"schema":1,"incidents":[null,null,[0,0,"early",0],null]}` {
		t.Fatalf("unexpected timing wire format %s", timing)
	}
}

func TestPlaybackHistoryRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, playHistoryName)
	open := func(release string) *playbackHistory {
		return startPlaybackHistory(dir, release, historyNow, atomicfile.WriteFileAt)
	}
	h := open("dev-" + strings.Repeat("a", 40))
	for range 2 {
		h.record(playHistoryEvent{outcome: "failed_start", failures: 1})
	}
	before := h.snapshot()
	h.close()
	h.close()
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("aaaaaaaa")) || before.Daily[0][1] != "dev" {
		t.Fatal("unsafe version or failed save")
	}
	next := open("v2026.12.1")
	if !reflect.DeepEqual(before, next.snapshot()) {
		t.Fatal("restart lost observations or merged identical minute incidents")
	}
	next.record(playHistoryEvent{outcome: "served"})
	next.close()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("invalid sidecar permissions")
	}
	restart := open("v2026.12.1")
	defer restart.close()
	if got := restart.snapshot(); got.Degraded || len(got.Daily) != 2 || len(got.Incidents) != 2 {
		t.Fatal("restart lost daily release split")
	}
}

func TestPlaybackHistoryRefusesUnsafeFiles(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	h.record(playHistoryEvent{outcome: "failed_start", failures: 1})
	h.close()
	good, err := os.ReadFile(filepath.Join(dir, playHistoryName))
	if err != nil {
		t.Fatal(err)
	}
	change := func(old, replacement string) string {
		t.Helper()
		if !bytes.Contains(good, []byte(old)) {
			t.Fatal("missing test fixture value", old)
		}
		return strings.Replace(string(good), old, replacement, 1)
	}
	for name, raw := range map[string]string{
		"empty": "", "partial": string(good[:len(good)/2]), "foreign": "{}",
		"too big": strings.Repeat("x", 32769), "unknown": `{"private":0,` + string(good[1:]),
		"duplicate key":     `{"schema":1,` + string(good[1:]),
		"schema":            change(`"schema":1`, `"schema":2`),
		"future":            change("2026-12-01T00:03Z", "2026-12-01T00:04Z"),
		"invalid date":      change("2026-12-01", "2026-11-31"),
		"bad release":       change("dev", "private"),
		"bad outcome":       change("failed_start", "private"),
		"wrong denominator": change(`"Attempts":1`, `"Attempts":2`),
		"overflow":          change(`"Failures":1`, `"Failures":4294967296`),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, playHistoryName)
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			assertHistoryFallback(t, dir)
			if got, err := os.ReadFile(path); err != nil || string(got) != raw {
				t.Fatal("bad file overwritten")
			}
		})
	}
	for _, mode := range []string{"symlink", "hardlink", "permissions", "fifo", "directory"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			other, path := filepath.Join(dir, "other"), filepath.Join(dir, playHistoryName)
			if err := os.WriteFile(other, good, 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch mode {
			case "symlink":
				err = os.Symlink(other, path)
			case "hardlink":
				err = os.Link(other, path)
			case "permissions":
				err = os.WriteFile(path, good, 0644)
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			assertHistoryFallback(t, dir)
			if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) {
				t.Fatal("unsafe entry replaced")
			}
		})
	}
}

func assertHistoryFallback(t *testing.T, dir string) {
	t.Helper()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	h.record(playHistoryEvent{outcome: "served"})
	h.close()
	if got := h.snapshot(); !got.Degraded || len(got.Daily) != 1 || len(got.Incidents) != 0 {
		t.Fatal("expected process-only fallback")
	}
}

func TestPlaybackHistoryRetention(t *testing.T) {
	dir := t.TempDir()
	var days atomic.Int64
	now := func() time.Time { return historyEpoch.AddDate(0, 0, int(days.Load())) }
	for i := range 41 {
		h := startPlaybackHistory(dir, fmt.Sprintf("v2026.12.%d", i), now, atomicfile.WriteFileAt)
		h.record(playHistoryEvent{outcome: "interrupted", failures: 1})
		h.close()
	}
	h := startPlaybackHistory(dir, "dev", now, atomicfile.WriteFileAt)
	days.Store(29)
	if got := h.snapshot(); !got.Truncated || got.Degraded || len(got.Daily) != 40 || len(got.Incidents) != 32 {
		t.Fatalf("retention boundaries %+v", got)
	}
	days.Store(30)
	if got := h.snapshot(); got.Truncated || len(got.Daily)+len(got.Incidents) != 0 {
		t.Fatal("expired incidents or truncation retained")
	}
	h.close()
	raw, err := os.ReadFile(filepath.Join(dir, playHistoryName))
	if err != nil || bytes.Contains(raw, []byte("2026-12-01")) {
		t.Fatal("shutdown without another record failed to prune expired rows")
	}
}

func TestPlaybackHistoryAsyncDrain(t *testing.T) {
	dir := t.TempDir()
	var saves atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	h := startPlaybackHistory(dir, "dev", historyNow, func(root *os.Root, path string, raw []byte, mode os.FileMode) error {
		if saves.Add(1) == 1 {
			close(started)
			<-release
		}
		return atomicfile.WriteFileAt(root, path, raw, mode)
	})
	event := playHistoryEvent{outcome: "served", eligible: true}
	h.record(event)
	<-started
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			h.record(event)
			_ = h.snapshot()
		})
	}
	wg.Wait()
	close(release)
	h.close()
	h.record(event)
	restart := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	defer restart.close()
	if saves.Load() > 2 || !reflect.DeepEqual(h.snapshot(), restart.snapshot()) ||
		restart.snapshot().Daily[0][2] != int64(101) {
		t.Fatal("coalescing or shutdown drain lost events")
	}
}

func TestPlaybackHistoryWriteFailure(t *testing.T) {
	dir := t.TempDir()
	old := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	old.record(playHistoryEvent{outcome: "short"})
	old.close()
	h := startPlaybackHistory(dir, "dev", historyNow, func(*os.Root, string, []byte, os.FileMode) error {
		return errors.New("private")
	})
	h.record(playHistoryEvent{outcome: "failed_start", failures: 1})
	h.close()
	if got := h.snapshot(); !got.Degraded || len(got.Incidents) != 1 {
		t.Fatal("failed write not visible in memory")
	}
	restart := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	defer restart.close()
	if !reflect.DeepEqual(old.snapshot(), restart.snapshot()) {
		t.Fatal("failed write damaged previous checkpoint")
	}
}

func maxPlaybackHistory(t *testing.T) *dashboardPlaybackHistory {
	t.Helper()
	const high = playHistoryCountLimit
	const release = "v2026.12.9999999999"
	h := &playbackHistory{now: historyNow}
	for range playHistoryDayLimit {
		h.state.Daily = append(h.state.Daily, playHistoryDay{"2026-12-01", release, playHistoryTally{
			high, high, high, high, high, high, high, high, high, high, playHistoryTimeLimit,
		}})
	}
	for range playHistoryIncidentLimit {
		h.state.Incidents = append(h.state.Incidents, playHistoryIncident{
			"2026-12-01T00:03Z", release, "failed_start", high, high, playHistoryTimeLimit, true, nil,
		})
	}
	sample := h.snapshot()
	raw, err := json.Marshal(sample)
	if err != nil || len(raw) > 12<<10 {
		t.Fatalf("playback history budget %d bytes: %v", len(raw), err)
	}
	t.Logf("playback history %d bytes", len(raw))
	return sample
}

func TestPlaybackHistoryCheckpointBounds(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	h.record(playHistoryEvent{outcome: "interrupted", failures: 1, eligible: true, stalls: 1, stallMS: 100})
	h.close()
	for name, invalidate := range map[string]func(*playHistoryState){
		"duplicate release":           func(s *playHistoryState) { s.Daily = append(s.Daily, s.Daily[0]) },
		"orphan incident":             func(s *playHistoryState) { s.Incidents[0].Release = "v2026.1.1" },
		"wrong minute":                func(s *playHistoryState) { s.Incidents[0].Minute = "2026-12-01T0:03Z" },
		"unexpected missing incident": func(s *playHistoryState) { s.Incidents = s.Incidents[:0] },
		"future day":                  func(s *playHistoryState) { s.Clipped = "2026-12-02" },
		"unaccounted stalls":          func(s *playHistoryState) { s.Incidents[0].Stalls++ },
		"unknown result":              func(s *playHistoryState) { s.Incidents[0].Outcome = "private" },
		"excess daily rows": func(s *playHistoryState) {
			for n := range 40 {
				next := s.Daily[0]
				next.Release = fmt.Sprintf("v2026.12.%d", 100+n)
				s.Daily = append(s.Daily, next)
			}
		},
		"excess incidents": func(s *playHistoryState) {
			for range 32 {
				s.Incidents = append(s.Incidents, s.Incidents[0])
				s.Daily[0].add(playHistoryEvent{outcome: "interrupted", failures: 1, eligible: true, stalls: 1, stallMS: 100})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := h.state.clone()
			invalidate(&s)
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := decodePlayHistory(raw, historyNow()); ok {
				t.Fatal("invalid checkpoint accepted")
			}
		})
	}
}

func TestPlaybackHistoryCounterLimit(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	h.record(playHistoryEvent{outcome: "served", failures: playHistoryCountLimit, eligible: true,
		stalls: playHistoryCountLimit, stallMS: playHistoryTimeLimit})
	h.record(playHistoryEvent{outcome: "interrupted", failures: 1})
	h.record(playHistoryEvent{outcome: "short", eligible: true, stalls: 1})
	h.record(playHistoryEvent{outcome: "private"})
	h.close()
	restart := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	defer restart.close()
	if got := restart.snapshot(); !got.Truncated || got.Degraded || len(got.Incidents) != 1 ||
		len(got.Daily) != 1 || got.Daily[0][2] != int64(1) || got.Daily[0][10] != int64(playHistoryCountLimit) {
		t.Fatal("counter saturation changed denominator or exposed invalid event")
	}
}

func TestPlaybackHistoryForeignReplacement(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	path := filepath.Join(dir, playHistoryName)
	if err := os.WriteFile(path, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	h.record(playHistoryEvent{outcome: "short"})
	h.close()
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "foreign" || !h.snapshot().Degraded {
		t.Fatal("writer replaced unexpected data")
	}
}

func TestPlaybackHistoryIdleCleanup(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	h.record(playHistoryEvent{outcome: "failed_start", failures: 1})
	h.close()
	now := func() time.Time { return historyEpoch.AddDate(0, 0, 30) }
	written := make(chan struct{}, 1)
	restart := startPlaybackHistory(dir, "dev", now, func(root *os.Root, path string, raw []byte, mode os.FileMode) error {
		err := atomicfile.WriteFileAt(root, path, raw, mode)
		written <- struct{}{}
		return err
	})
	defer restart.close()
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("startup expired no history without new play")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, playHistoryName)); err != nil || bytes.Contains(raw, []byte("2026-12-01")) {
		t.Fatal("expired date still persisted")
	}
}

func TestPlaybackHistoryDirectory(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	assertHistoryFallback(t, link)
	if err := os.Chmod(dir, 0770); err != nil {
		t.Fatal(err)
	}
	assertHistoryFallback(t, dir)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(dir, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		assertHistoryFallback(t, dir)
	}
}

func TestPlaybackHistoryClockRollback(t *testing.T) {
	dir := t.TempDir()
	var minutes atomic.Int64
	now := func() time.Time { return historyEpoch.Add(time.Duration(minutes.Load()) * time.Minute) }
	h := startPlaybackHistory(dir, "dev", now, atomicfile.WriteFileAt)
	defer h.close()
	failure := playHistoryEvent{outcome: "failed_start", failures: 1}
	minutes.Store(2)
	h.record(failure)
	minutes.Store(1)
	h.record(failure)
	if got := h.snapshot(); !got.Degraded || len(got.Daily) != 0 || len(got.Incidents) != 0 {
		t.Fatal("future evidence or incomplete totals exposed during clock rollback")
	}
	minutes.Store(3)
	h.record(failure)
	got := h.snapshot()
	if !got.Degraded || !got.Truncated || len(got.Incidents) != 2 || len(got.Daily) != 1 ||
		got.Daily[0][2] != int64(2) || got.Incidents[0][0] != "2026-12-01T00:05Z" ||
		got.Incidents[1][0] != "2026-12-01T00:06Z" {
		t.Fatal("rollback corrupted the recovered sample")
	}
}

func TestPlaybackHistoryClippedResidual(t *testing.T) {
	const day = "2026-12-01"
	for _, tc := range []struct {
		name     string
		all      playHistoryTally
		incident playHistoryEvent
		want     bool
	}{
		{"missing failure", playHistoryTally{Attempts: 2, FailedStart: 2, Failures: 2},
			playHistoryEvent{outcome: "failed_start", failures: 2}, false},
		{"missing stall", playHistoryTally{Attempts: 2, Served: 2, Stalled: 2, Eligible: 2, Stalls: 2},
			playHistoryEvent{outcome: "served", eligible: true, stalls: 2}, false},
		{"ineligible stalled", playHistoryTally{Attempts: 2, Served: 2, Recovered: 1, Failures: 1, Stalled: 1, Eligible: 1, Stalls: 1},
			playHistoryEvent{outcome: "served", failures: 1, eligible: true}, false},
		{"remaining time without stall", playHistoryTally{Attempts: 2, Served: 2, Stalled: 1, Eligible: 2, Stalls: 1, StallMS: 40},
			playHistoryEvent{outcome: "served", eligible: true, stalls: 1, stallMS: 20}, false},
		{"feasible failure", playHistoryTally{Attempts: 2, FailedStart: 2, Failures: 3},
			playHistoryEvent{outcome: "failed_start", failures: 2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := playHistoryState{Schema: 1, Clipped: day}
			s.add(historyNow(), "dev", tc.incident)
			s.Daily[0].playHistoryTally = tc.all
			if s.valid(historyNow()) != tc.want {
				t.Fatal("unexpected clipped checkpoint validity")
			}
		})
	}
}

func TestPlaybackHistoryFinishedPlay(t *testing.T) {
	newTestApp(t)
	playEnv(t, false)
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "v2026.12.3", historyNow, atomicfile.WriteFileAt)
	defer h.close()
	prev := processPlaybackHistory.Swap(h)
	defer processPlaybackHistory.Store(prev)
	s := playStarted(t)
	playRead(t, srcFetchBlock, 0, 0, false, nil)
	s.closeSession()
	if len(h.snapshot().Daily) != 0 {
		t.Fatal("unconfirmed scan counted")
	}
	s = playStarted(t)
	s.confirmed.Store(true)
	playRead(t, srcFetchBlock, 0, 0, false, nil)
	globalOpenTracker.Inc(rHash, playPath)
	defer globalOpenTracker.Dec(rHash, playPath)
	closeAllSessions()
	finishAllPlays()
	h.close()
	restart := startPlaybackHistory(dir, "v2026.12.4", historyNow, atomicfile.WriteFileAt)
	defer restart.close()
	got := restart.snapshot()
	if got.timing == nil || got.timing.Incidents[0] == nil || *got.timing.Incidents[0] != [4]any{int64(0), int64(0), "early", nil} {
		t.Fatal("terminal failure timing missing after shutdown and restart")
	}
	if got.Degraded || len(got.Daily) != 1 || got.Daily[0][2] != int64(1) ||
		len(got.Incidents) != 1 || got.Incidents[0][2] != "failed_start" ||
		got.Incidents[0][4] != nil || got.Incidents[0][5] != nil {
		t.Fatalf("zero-byte shutdown outcome missing or counted twice: %+v", got)
	}
}

func TestPlaybackHistoryReplay(t *testing.T) {
	newTestApp(t)
	playEnv(t, false)
	path, _ := playedEnv(t)
	h := startPlaybackHistory(t.TempDir(), "dev", historyNow, atomicfile.WriteFileAt)
	defer h.close()
	prev := processPlaybackHistory.Swap(h)
	defer processPlaybackHistory.Store(prev)
	serve := func() {
		d := deliveryRequest{startedAt: ttffNow().UnixNano()}
		stageRead(context.WithValue(t.Context(), deliveryKey{}, &d), path, srcFetchBlock,
			2*time.Second, 2<<20, 0, stallRolePrimary)
		d.commit(2 << 20)
	}
	postWebhook(t, evPayload("media.play"))
	serve()
	ttffReadFailed(t.Context(), path)
	postWebhook(t, evPayload("media.stop"))
	postWebhook(t, evPayload("media.stop"))
	ttffReadFailed(t.Context(), path)
	postWebhook(t, evPayload("media.play"))
	ttffReadFailed(t.Context(), path)
	serve()
	postWebhook(t, evPayload("media.stop"))
	mustSession(t, path).closeSession()
	got := h.snapshot()
	want := [13]any{"2026-12-01", "dev", int64(2), int64(0), int64(1), int64(1), int64(0),
		int64(1), int64(2), int64(2), int64(2), int64(2), int64(4000)}
	if len(got.Daily) != 1 || got.Daily[0] != want || len(got.Incidents) != 2 ||
		got.Incidents[0][2] != "interrupted" || got.Incidents[1][2] != "served" {
		t.Fatalf("unexpected replay history: %+v", got)
	}
}

func TestPlaybackHistoryBeforeVerdict(t *testing.T) {
	newTestApp(t)
	playEnv(t, true)
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	defer h.close()
	prev := processPlaybackHistory.Swap(h)
	defer processPlaybackHistory.Store(prev)
	s := playStarted(t)
	s.confirmed.Store(true)
	s.openedAt.Store(time.Now().Add(-time.Minute).UnixNano())
	playRead(t, srcFetchBlock, ttffDeepReadOff, 0, false, nil)
	entered, unlock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	native.ReachabilityOutcome = func(native.Outcome) { close(entered); <-unlock }
	go func() { defer close(done); s.closeSession() }()
	defer func() { close(unlock); <-done }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected blocked verdict after detaching confirmed failure")
	}
	if _, ok := sessions.Load(playPath); ok {
		t.Fatal("blocked verdict still visible to shutdown")
	}
	steps := new(shutdownRecorder).stepsFor(false)
	steps.closeSessions = closeAllSessions
	steps.stopBackground = h.close
	if shutdown(steps, 2*time.Second, time.Second) != 0 {
		t.Fatal("shutdown failed")
	}
	select {
	case <-h.done:
	default:
		t.Fatal("writer did not drain before shutdown deadline")
	}
	assertOnePersistedFailure(t, dir)
}

func TestPlaybackHistoryExternalUnmount(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			newTestApp(t)
			playEnv(t, true)
			dir := t.TempDir()
			h := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
			defer h.close()
			prev := processPlaybackHistory.Swap(h)
			defer processPlaybackHistory.Store(prev)
			s := playStarted(t)
			s.confirmed.Store(true)
			s.openedAt.Store(time.Now().Add(-time.Minute).UnixNano())
			playRead(t, srcFetchBlock, ttffDeepReadOff, 0, false, nil)
			if held {
				globalOpenTracker.Inc(rHash, playPath)
				defer globalOpenTracker.Dec(rHash, playPath)
				s.closeSession()
			}
			native.ReachabilityOutcome = func(native.Outcome) { t.Error("external unmount issued a new verdict") }
			h.closeAfterUnmount()
			if !playbackConfirmed(playPath) || globalOpenTracker.IsPathOpen(playPath) != held {
				t.Fatal("external unmount changed playback or handle state")
			}
			assertOnePersistedFailure(t, dir)
		})
	}
}

func assertOnePersistedFailure(t *testing.T, dir string) {
	t.Helper()
	restart := startPlaybackHistory(dir, "dev", historyNow, atomicfile.WriteFileAt)
	defer restart.close()
	got := restart.snapshot()
	if got.Degraded || len(got.Daily) != 1 || got.Daily[0][2] != int64(1) ||
		len(got.Incidents) != 1 || got.Incidents[0][2] != "failed_start" {
		t.Fatal("failed attempt lost or counted twice across restart")
	}
}
