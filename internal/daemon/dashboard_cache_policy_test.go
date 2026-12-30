package daemon

import (
	"strings"
	"testing"
	"time"

	"flodni/internal/rolling"
	"flodni/internal/usenet"
)

func TestCachePolicyDashboardAndMetrics(t *testing.T) {
	setupDashboardPlayback(t)
	raCache.Put("/private/fixture.mkv", 0, 4095, make([]byte, 4096))
	if got := getDashboard(t); got["playback_protection"] != nil || got["rolling_cache"] != nil {
		t.Fatal("diagnostics exposed without read scope")
	}
	p := dashboardEvidence(t, "playback_protection")
	if len(p) != 6 || p["additional_bytes"] != 4096 || p["protected_bytes"] != 0 || p["positions"] != 0 {
		t.Fatal(p)
	}
	body := scrape(t).Body.String()
	for _, line := range []string{
		"flodni_readahead_additional_bytes 4096", "flodni_readahead_protected_bytes 0",
		"flodni_readahead_playback_positions 0", "flodni_readahead_protected_evictions_total ",
		"flodni_readahead_secondary_fills_total ", "flodni_readahead_stops_preserved_total ",
		"flodni_rolling_cache_writes_blocked 0", "flodni_rolling_cache_enabled 0", "flodni_rolling_cache_ready 0", "flodni_rolling_cache_limit_bytes 4294967296",
		"flodni_rolling_cache_file_limit_bytes 1073741824", "flodni_rolling_cache_write_limit_bytes_24h 17179869184",
		"flodni_rolling_cache_used_bytes 0", "flodni_rolling_cache_pending_bytes 0", "flodni_rolling_cache_written_bytes_24h 0",
		"flodni_rolling_cache_hit_bytes_total 0", "flodni_rolling_cache_misses_total 0", "flodni_rolling_cache_saved_bytes_total 0",
		"flodni_rolling_cache_skipped_bytes_total 0", "flodni_rolling_cache_errors_total 0",
		`flodni_read_bytes_total{source="rolling_hit"} `, `flodni_read_duration_seconds_count{source="rolling_hit"} `,
	} {
		if !strings.Contains(body, "\n"+line) {
			t.Errorf("missing %s", line)
		}
	}
	if strings.Contains(body, "fixture.mkv") {
		t.Fatal("path in metrics")
	}
}

func TestRollingDiskTotals(t *testing.T) {
	d := deliveryStats{WarmupHeadBytes: 1, WarmupTailBytes: 2, RollingBytes: 4, RAMBytes: 8, TorrentBytes: 15}
	if io := dashboardIOFrom(0, d, usenet.TrafficStats{}); io.DiskBytes != 7 {
		t.Fatalf("combined disk bytes %d", io.DiskBytes)
	}
	var h dashboardActivityHistory
	now := time.Now()
	h.sample(now.Add(-time.Second), 0, &deliveryStats{})
	h.sample(now, 15, &d)
	if a, _ := h.snapshot(now, nil); a == nil || a.DiskBytes == nil || *a.DiskBytes != 7 {
		t.Fatal("activity omitted rolling reads")
	}
}

type blockedRollingStore struct{ rollingFixture }

func (*blockedRollingStore) Stats() rolling.Stats {
	return rolling.Stats{WritesBlocked: true, UsedBytes: 5, HitsBytes: 6, Errors: 1}
}

func TestRollingBlockedStillReportsHits(t *testing.T) {
	setupDashboardPlayback(t)
	old := activeRolling.Swap(newRollingCache(&blockedRollingStore{}))
	t.Cleanup(func() { activeRolling.Store(old) })
	_, r := summarizeCachePolicy()
	if !r.Ready || !r.WritesBlocked || r.Used != 5 || r.HitBytes != 6 || r.Errors != 1 {
		t.Fatal(r)
	}
	body := scrape(t).Body.String()
	for _, line := range []string{"flodni_rolling_cache_ready 1", "flodni_rolling_cache_writes_blocked 1", "flodni_rolling_cache_hit_bytes_total 6"} {
		if !strings.Contains(body, "\n"+line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
}
