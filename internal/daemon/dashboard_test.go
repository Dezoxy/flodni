package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"
)

func getDashboard(t *testing.T) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	handleDashboard(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("dashboard: status %d, headers %v", rec.Code, rec.Header())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func checkDashboardSeconds(t *testing.T, value any, since, before, after time.Time) {
	t.Helper()
	n, ok := value.(float64)
	low, high := before.Sub(since)/time.Second, after.Sub(since)/time.Second
	if !ok || n != float64(int64(n)) || n < float64(low) || n > float64(high) {
		t.Fatalf("elapsed seconds = %v, want integer in [%d, %d]", value, low, high)
	}
}

func TestDashboardSummary(t *testing.T) {
	useFreshReadPath(t)
	resetSessionState(t)
	resetSwarmSnapshot(t)
	open := &TTFFSession{path: "/private/example.mkv", hash: "private-hash"}
	sessions.Store(open.path, open)
	closedSessions.add(sessionRecord{Path: "/private/closed.mkv"})
	raCache.Put(open.path, 0, 4095, make([]byte, 4096))
	f := &fakeSwarm{open: []swarmObservation{
		{Hash: open.hash, SwarmSignal: torr.SwarmSignal{
			Peers: 4, SeedersKnown: true, Seeders: 2, RateBps: 100.9, LastPieceAt: time.Now(),
		}},
		{Hash: "other-hash", SwarmSignal: torr.SwarmSignal{
			Peers: 2, SeedersKnown: true, Seeders: 1, RateBps: 42.9,
		}},
	}}
	refreshSwarmSnapshot(f.list)
	// Publish a stale sample. Reading the summary must not refresh it.
	stale := *swarmSnapshot.Load()
	stale.observedAt = time.Now().Add(-3 * swarmSignalInterval)
	swarmSnapshot.Store(&stale)
	before := time.Now()
	got := getDashboard(t)
	after := time.Now()
	swarm, ok := got["swarm"].(map[string]any)
	if !ok {
		t.Fatalf("missing swarm: %v", got)
	}
	checkDashboardSeconds(t, got["uptime_seconds"], startTime, before, after)
	checkDashboardSeconds(t, swarm["age_seconds"], stale.observedAt, before, after)
	// The entire response is allowlisted, including the absence of paths,
	// hashes, individual session details on an open listener and last-piece timestamps.
	want := map[string]any{
		// Nested storage fields have a separate allowlist in TestDashboardStorageDisabled.
		"cache": got["cache"], "usenet": got["usenet"],
		"version": AppVersion, "uptime_seconds": got["uptime_seconds"], "open_sessions": float64(1),
		"sessions_visible": false, "sessions": []any{},
		"memory": map[string]any{
			"used_bytes": float64(4096), "active_bytes": float64(4096),
			"budget_bytes": float64(gc().ReadAheadBudget), "entries": float64(1),
		},
		"swarm": map[string]any{
			"active": float64(2), "peers": float64(6), "seeders": float64(3),
			"rate_bps": float64(142), "age_seconds": swarm["age_seconds"],
		},
	}
	if !reflect.DeepEqual(got, want) || f.calls != 1 || swarmSnapshot.Load() != &stale {
		t.Fatalf("dashboard = %#v, want %#v, source calls %d", got, want, f.calls)
	}
}

func TestDashboardUnknownAndEmptySwarm(t *testing.T) {
	useFreshReadPath(t)
	resetSwarmSnapshot(t)
	if s, ok := getDashboard(t)["swarm"]; !ok || s != nil {
		t.Fatalf("before first observation swarm = %v, present %t", s, ok)
	}
	f := &fakeSwarm{}
	before := time.Now()
	refreshSwarmSnapshot(f.list)
	empty := getDashboard(t)["swarm"].(map[string]any)
	checkDashboardSeconds(t, empty["age_seconds"], before, before, time.Now())
	for _, field := range []string{"active", "peers", "seeders", "rate_bps"} {
		if empty[field] != float64(0) {
			t.Errorf("empty swarm %s = %v, want zero", field, empty[field])
		}
	}
	f.open = []swarmObservation{
		{Hash: "one", SwarmSignal: torr.SwarmSignal{Peers: 2, SeedersKnown: true, Seeders: 1}},
		{Hash: "two", SwarmSignal: torr.SwarmSignal{Peers: 1}},
	}
	refreshSwarmSnapshot(f.list)
	partial := getDashboard(t)["swarm"].(map[string]any)
	if n, ok := partial["seeders"]; !ok || n != nil || partial["peers"] != float64(3) {
		t.Fatalf("partial swarm = %v", partial)
	}
}

func TestDashboardGetOnly(t *testing.T) {
	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleDashboard(rec, httptest.NewRequest(method, "/api/dashboard/v1", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
			t.Errorf("%s: status %d, Allow %q", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
}
