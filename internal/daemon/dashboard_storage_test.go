package daemon

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"flodni/internal/usenet"
	"flodni/internal/usenet/retention"
	"flodni/internal/usenetcache"
	"flodni/internal/warmup"
)

func setupDashboardStorage(t *testing.T) *App {
	t.Helper()
	useFreshReadPath(t)
	previous := warmup.DiskWarmup
	warmup.DiskWarmup = nil
	t.Cleanup(func() { warmup.DiskWarmup = previous })
	return newTestApp(t)
}

func dashboardStorageRows(t *testing.T) (map[string]any, map[string]any) {
	t.Helper()
	summary := getDashboard(t)
	cache, hasCache := summary["cache"].(map[string]any)
	u, hasUsenet := summary["usenet"].(map[string]any)
	if !hasCache || !hasUsenet {
		t.Fatalf("dashboard missing cache or Usenet summary")
	}
	return cache, u
}

func TestDashboardStorageDisabled(t *testing.T) {
	setupDashboardStorage(t)
	cache, u := dashboardStorageRows(t)
	zero := float64(0)
	wantCache := map[string]any{
		"enabled": false, "ready": false, "degraded": false, "tracked_bytes": nil, "limit_bytes": zero,
		"heads": zero, "tails": zero, "evicted_heads": zero, "evicted_tails": zero,
		"unverified_drops": zero, "write_queue_drops": zero, "queued": zero, "paused": false,
		"warmed": zero, "failed": zero, "no_room": zero,
		"volume": map[string]any{
			"enabled": false, "startup_verified": false, "used_bytes": nil, "limit_bytes": zero,
			"reserved_bytes": zero, "refusals": zero,
		},
	}
	wantUsenet := map[string]any{
		"enabled": false, "ready": false, "degraded": false, "connections": zero,
		"catalog": map[string]any{
			"usage_known": false, "used_bytes": nil, "limit_bytes": zero, "releases": zero,
			"invalid": zero, "locked": zero, "unloaded": zero, "remnants": zero,
		},
		"window_cache": map[string]any{
			"enabled": false, "ready": false, "used_bytes": nil, "limit_bytes": zero,
			"hits": zero, "misses": zero, "writes": zero, "refusals": zero, "evictions": zero, "corrupt": zero,
		},
		"window_warmup": map[string]any{
			"enabled": false, "ready": false, "queued": zero, "inflight": false, "paused": false,
			"enqueued": zero, "dropped": zero, "completed": zero, "skipped": zero, "failed": zero,
			"pauses": zero, "canceled": zero, "fetch_starts": zero, "estimated_bytes": zero, "fetched_bytes": zero,
		},
	}
	if !reflect.DeepEqual(cache, wantCache) || !reflect.DeepEqual(u, wantUsenet) {
		t.Fatalf("unexpected disabled storage fields: cache=%v usenet=%v", cache, u)
	}
}

func TestDashboardStorageUnavailable(t *testing.T) {
	a := setupDashboardStorage(t)
	a.cacheVolume = warmup.OpenAllocationGuard("relative", 16)
	a.usenet = &usenetRuntime{
		enabled: true, reason: "private runtime reason", detail: "private runtime detail",
		connections: 8, catalogQuota: 2 << 20,
		windowCache:  usenetWindowCacheStatus{Enabled: true, Reason: "private path", LimitBytes: 64 << 20},
		windowWarmup: usenetWindowWarmupStatus{Enabled: true, Reason: "private failure"},
	}
	cache, u := dashboardStorageRows(t)
	volume := cache["volume"].(map[string]any)
	if cache["enabled"] != true || cache["degraded"] != true || cache["ready"] != false || cache["tracked_bytes"] != nil ||
		volume["enabled"] != true || volume["startup_verified"] != false || volume["limit_bytes"] != float64(16<<30) || volume["used_bytes"] != nil {
		t.Fatalf("unavailable disk: %v", cache)
	}
	catalog := u["catalog"].(map[string]any)
	window := u["window_cache"].(map[string]any)
	if u["enabled"] != true || u["ready"] != false || u["degraded"] != true || u["connections"] != float64(8) ||
		catalog["used_bytes"] != nil || catalog["limit_bytes"] != float64(2<<20) || catalog["usage_known"] != false ||
		window["ready"] != false || window["used_bytes"] != nil || window["limit_bytes"] != float64(64<<20) {
		t.Fatalf("unavailable Usenet: %v", u)
	}
	for _, fields := range []map[string]any{u, window, u["window_warmup"].(map[string]any)} {
		for k, value := range fields {
			if _, ok := value.(string); ok {
				t.Fatalf("untrusted text exposed in %s", k)
			}
		}
	}
}

// A nil embedded Fetcher or WindowStore panics on any provider or media operation.
type dashboardNoFetch struct{ usenet.Fetcher }

func TestDashboardStorageReady(t *testing.T) {
	a := setupDashboardStorage(t)
	warmup.DiskWarmup = &warmup.DiskWarmupCache{}
	lib, err := usenet.OpenWithQuota(t.TempDir(), dashboardNoFetch{}, 3<<20)
	if err != nil {
		t.Fatal(err)
	}
	store := &testUsenetWindowStore{stats: usenetcache.Stats{
		UsedBytes: 99, LimitBytes: 128 << 20, Hits: 1, Misses: 2, Writes: 3, Refusals: 4, Evictions: 5, Corrupt: 6,
	}}
	a.usenet = &usenetRuntime{
		enabled: true, library: lib, connections: 4,
		windowCache: usenetWindowCacheStatus{Enabled: true, Ready: true}, windowStore: store,
	}
	cache, u := dashboardStorageRows(t)
	if cache["ready"] != true || cache["degraded"] != false || cache["tracked_bytes"] != float64(0) ||
		cache["limit_bytes"] != float64(warmup.CounterStats().QuotaBytes) {
		t.Fatalf("ready disk: %v", cache)
	}
	catalog := u["catalog"].(map[string]any)
	if u["ready"] != true || u["degraded"] != false || u["connections"] != float64(4) ||
		catalog["used_bytes"] != float64(0) || catalog["limit_bytes"] != float64(3<<20) || catalog["usage_known"] != true {
		t.Fatalf("ready Usenet: %v", u)
	}
	window := u["window_cache"].(map[string]any)
	for key, n := range map[string]int{"used_bytes": 99, "limit_bytes": 128 << 20, "hits": 1, "misses": 2, "writes": 3, "refusals": 4, "evictions": 5, "corrupt": 6} {
		if window[key] != float64(n) {
			t.Errorf("%s = %v, want %d", key, window[key], n)
		}
	}
	a.usenet.reason = "private startup issue"
	store.stats.Hits++
	_, u = dashboardStorageRows(t)
	if u["ready"] != true || u["degraded"] != true || u["window_cache"].(map[string]any)["hits"] != float64(2) {
		t.Fatalf("ready but degraded or stale: %v", u)
	}
}

func TestDashboardStorageLegacyFailure(t *testing.T) {
	setupDashboardStorage(t)
	cache := summarizeCache(warmup.StartInfo{LegacyRequested: true}, addWarmer.Stats())
	if !cache.Enabled || !cache.Degraded || cache.Ready || cache.TrackedBytes != nil {
		t.Fatalf("legacy disk failure: %+v", cache)
	}
}

func TestDashboardCatalogRetirement(t *testing.T) {
	a := setupDashboardStorage(t)
	lib, err := usenet.OpenWithQuota(t.TempDir(), dashboardNoFetch{}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r := retention.Report{Version: 1, AsOf: now.Add(-time.Hour), Mode: "apply", Status: "ok",
		GraceDays: 14, QuotaBytes: 1 << 20, Active: retention.Total{Count: 1, Bytes: 100},
		Referenced: retention.Total{Count: 1, Bytes: 100}}
	a.usenet = &usenetRuntime{enabled: true, library: lib, retention: &r}
	if n := testing.AllocsPerRun(100, func() { _ = summarizeRetirement(&r, now) }); n != 0 {
		t.Fatalf("report sampling allocated %.0f times", n)
	}
	_, row := dashboardStorageRows(t)
	report := row["retirement"].(map[string]any)
	stats := report["stats"].(map[string]any)
	if len(report) != 4 || report["age_seconds"].(float64) < 3600 || report["mode"] != "apply" ||
		report["status"] != "ok" || len(stats) != 11 || stats["grace_days"] != float64(14) ||
		stats["growth_bytes_per_day"] != nil || stats["days_to_quota"] != nil ||
		stats["referenced"].(map[string]any)["bytes"] != float64(100) {
		t.Fatal("wrong report projection or extra private fields")
	}
	for _, status := range []string{"deferred", "failed"} {
		r.Status = status
		_, row = dashboardStorageRows(t)
		report = row["retirement"].(map[string]any)
		if len(report) != 3 || report["status"] != status {
			t.Fatal("incomplete pass exposed counts")
		}
	}
	r.Status = "ok"
	for _, change := range []func(*retention.Report){
		func(r *retention.Report) { r.Mode = "private" },
		func(r *retention.Report) { r.Mode = "preview" },
		func(r *retention.Report) { r.Status = "private" },
		func(r *retention.Report) { r.Active.Bytes++ },
		func(r *retention.Report) { r.AsOf = now.Add(time.Hour) },
	} {
		bad := r
		change(&bad)
		a.usenet.retention = &bad
		_, row = dashboardStorageRows(t)
		if _, ok := row["retirement"]; ok || row["ready"] != true {
			t.Fatal("bad maintenance report affected catalog readiness or reached viewer")
		}
	}
}

func TestDashboardStorageOmitsOnlyBusyBlock(t *testing.T) {
	setupDashboardStorage(t)
	for _, busy := range []string{"cache", "usenet"} {
		var summary dashboardSummary
		if busy != "cache" {
			summary.Cache = summarizeCache(warmup.StartInfo{}, addWarmer.Stats())
		}
		if busy != "usenet" {
			summary.Usenet = summarizeUsenet()
		}
		body, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"cache", "usenet", "memory", "open_sessions"} {
			if _, present := fields[key]; present == (key == busy) {
				t.Errorf("busy %s, %s present = %v", busy, key, present)
			}
		}
	}
}
