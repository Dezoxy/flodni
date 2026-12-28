package daemon

import (
	"errors"
	"flodni/internal/flog"
	"flodni/internal/gostorm/native"
	"flodni/internal/promtext"
	"flodni/internal/warmup"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPromHistogramConversion(t *testing.T) {
	var h TTFFHistogram
	for _, ms := range []int64{0, 1, 2, 10000, 11000} {
		h.Add(time.Duration(ms) * time.Millisecond)
	}
	var w promtext.Writer
	w.Histogram("t_seconds", "t", promHistogram(&h))
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	out := string(w.Bytes())
	for _, want := range []string{
		`t_seconds_bucket{le="0.001"} 2`,
		`t_seconds_bucket{le="0.005"} 3`,
		`t_seconds_bucket{le="3"} 3`,
		`t_seconds_bucket{le="10"} 4`,
		`t_seconds_bucket{le="+Inf"} 5`,
		`t_seconds_sum 21.003`,
		`t_seconds_count 5`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestSubMillisecondReadsAddToSum(t *testing.T) {
	var h TTFFHistogram
	h.Add(400 * time.Microsecond)
	h.Add(1500 * time.Microsecond) // above 1 ms: the 5 ms bucket, not the 1 ms one
	h.Add(-time.Second)            // clamped to 0
	var w promtext.Writer
	w.Histogram("t_seconds", "t", promHistogram(&h))
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	out := string(w.Bytes())
	for _, want := range []string{
		`t_seconds_bucket{le="0.001"} 2`,
		`t_seconds_bucket{le="0.005"} 3`,
		`t_seconds_sum 0.0019`,
		`t_seconds_count 3`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// The JSON view keeps milliseconds: the max is whole ms, the average is in ms.
	if h.Max() != 1 {
		t.Errorf("Max = %v ms, want 1", h.Max())
	}
	if got := h.Avg(); got < 0.63 || got > 0.64 {
		t.Errorf("Avg = %v ms, want 1.9/3", got)
	}
}

func TestPromBucketBoundsUnchanged(t *testing.T) {
	var w promtext.Writer
	var h TTFFHistogram
	w.Histogram("t_seconds", "t", promHistogram(&h))
	out := string(w.Bytes())
	for _, le := range []string{"0.001", "0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "3", "10", "30", "60", "120", "+Inf"} {
		if !strings.Contains(out, `t_seconds_bucket{le="`+le+`"} 0`) {
			t.Errorf("bucket le=%s missing:\n%s", le, out)
		}
	}
	if n := strings.Count(out, "_bucket{"); n != 15 {
		t.Errorf("%d buckets, want 15", n)
	}
	var wh promtext.Writer
	wh.Histogram("h_seconds", "h", promtext.Histogram{Bounds: warmup.WarmupDurationBoundsSeconds, Counts: make([]int64, 8)})
	for _, le := range []string{"2", "5", "10", "15", "30", "60", "120", "+Inf"} {
		if !strings.Contains(string(wh.Bytes()), `h_seconds_bucket{le="`+le+`"} 0`) {
			t.Errorf("warmup bucket le=%s missing", le)
		}
	}
}

func scrape(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handlePrometheus(rec, httptest.NewRequest(http.MethodGet, "/metrics/prometheus", nil))
	return rec
}

// Read the exported counters so the deadline tests also exercise their
// label mapping. Compare deltas because the counters live across tests.
type fuseTimeoutCounts struct {
	total, short, long, guard int64
}

func fuseTimeoutSnapshot(t *testing.T) fuseTimeoutCounts {
	t.Helper()
	body := scrape(t).Body.String()
	const name = "flodni_torrent_fuse_read_timeouts_total"
	if !strings.Contains(body, "# TYPE "+name+" counter\n") || strings.Count(body, "\n"+name) != 3 {
		t.Fatal("expected exactly three torrent timeout counter series")
	}
	value := func(series string) int64 {
		t.Helper()
		_, tail, ok := strings.Cut(body, "\n"+series+" ")
		raw, _, _ := strings.Cut(tail, "\n")
		n, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil {
			t.Fatalf("missing or invalid counter %s", series)
		}
		return n
	}
	return fuseTimeoutCounts{
		total: value("flodni_fuse_read_timeouts_total"),
		short: value(name + `{outcome="short_expired"}`),
		long:  value(name + `{outcome="long_expired"}`),
		guard: value(name + `{outcome="retry_guard"}`),
	}
}

func (before fuseTimeoutCounts) check(t *testing.T, want fuseTimeoutCounts) {
	t.Helper()
	a := fuseTimeoutSnapshot(t)
	got := fuseTimeoutCounts{a.total - before.total, a.short - before.short, a.long - before.long, a.guard - before.guard}
	if got != want {
		t.Errorf("FUSE timeout changes = %+v, want %+v", got, want)
	}
}

func TestHandlePrometheus(t *testing.T) {
	rec := scrape(t)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("content type %q", got)
	}
	if err := promtext.Lint(rec.Body.Bytes()); err != nil {
		t.Fatalf("scrape fails Lint: %v\n%s", err, rec.Body)
	}
	body := rec.Body.String()
	for _, fam := range []string{
		"flodni_build_info", "process_start_time_seconds",
		"flodni_session_first_byte_seconds", "flodni_session_first_deep_read_seconds",
		"flodni_seek_read_duration_seconds", "flodni_read_duration_seconds", "flodni_read_bytes_total",
		"flodni_sessions_closed_total", "flodni_dead_swarm_verdicts_total",
		"flodni_warmup_evictions_total", "flodni_warmup_evicted_bytes_total",
		"flodni_cache_volume_guard_enabled", "flodni_cache_volume_available", "flodni_cache_volume_limit_bytes",
		"flodni_cache_volume_used_bytes", "flodni_cache_volume_reserved_bytes", "flodni_cache_volume_refusals_total",
		"flodni_warm_catchup_evictions_total", "flodni_warm_catchup_evicted_bytes_total",
		"flodni_playback_starts_total", "flodni_played_marks_total", "flodni_warmup_cold_reopen_total",
		"flodni_warmup_unverified_drops_total", "flodni_warmup_write_queue_drops_total",
		"flodni_readahead_cache_bytes", "flodni_readahead_cache_active_bytes", "flodni_readahead_cache_entries",
		"flodni_fuse_read_timeouts_total", "flodni_torrent_fuse_read_timeouts_total",
		"flodni_fuse_short_reads_total", "flodni_fuse_short_read_results_total", "flodni_fetch_dedup_total",
		"flodni_virtual_mkv_first_read_seconds", "flodni_subtitle_prepare_seconds", "flodni_subtitle_prepare_retries_total",
		"flodni_subtitle_plan_cache_lookups_total", "flodni_subtitle_plan_cache_write_failures_total", "flodni_subtitle_verified_fetch_bytes_total",
		"flodni_subtitle_plan_cache_bytes", "flodni_subtitle_plan_cache_quota_bytes", "flodni_subtitle_plan_cache_inventory_ready", "flodni_subtitle_plan_cache_records",
		"flodni_subtitle_pass_state", "flodni_subtitle_pass_files", "flodni_subtitle_pass_ready", "flodni_subtitle_pass_network_bytes",
		"flodni_subtitle_pass_audit_losses_total",
		"flodni_unconfirmed_read_bytes_total", "flodni_unconfirmed_read_sessions_total",
		"flodni_unconfirmed_read_refused_reads_total", "flodni_unconfirmed_read_holds_total",
		"flodni_unconfirmed_read_confirmed_after_refusal_total",
		"flodni_reader_budget_readahead_overshoot_bytes_total", "flodni_reader_budget_attributed_fill_bytes_total",
		"flodni_playback_webhooks_received_total", "flodni_playback_webhook_match_rule_total", "flodni_warm_fills_total",
		"flodni_playback_webhook_last_timestamp_seconds", "flodni_unconfirmed_read_last_session_timestamp_seconds", "flodni_warning",
		"flodni_torrent_idle_closes_total", "flodni_torrent_reopens_total", "flodni_read_stalls_total", "flodni_read_stall_peers_total", "flodni_read_stall_peer_sum_total", "flodni_read_stall_willing_idle_total", "flodni_confirmed_playback_seconds_total",
		"flodni_keepalive_releases_total", "flodni_keepalive_evicted_total", "flodni_keepalive_held_torrents", "flodni_reannounce_total", "flodni_private_torrents_early_announce",
		"flodni_wake_refused_total",
		"flodni_warm_fill_bytes_total", "flodni_warm_cache_failures_total", "flodni_warm_queue_files", "flodni_warm_paused",
		"flodni_warm_policy_cold_files", "flodni_warm_policy_skipped_total",
		"flodni_stub_index_mismatch_total", "flodni_playing_sessions_without_pump", "flodni_pump_watchdog_restarts_total",
		"flodni_engine_short_reads_total", "flodni_engine_short_read_repairs_total", "flodni_engine_peer_redials_total", "flodni_tracker_tls_verify_failures_total", "flodni_engine_db_write_errors_total", "flodni_sessions_open",
		"flodni_engine_hedge_triggers_total", "flodni_engine_hedge_outcomes_total", "flodni_engine_peer_ejects_total", "flodni_engine_peer_churn_drops_total",
		"flodni_engine_gradient2_backoff_samples_total", "flodni_readahead_evictions_total", "flodni_readahead_evictions_near_player_total", "flodni_warmup_head_fill_duration_seconds",
		"flodni_readahead_refetched_bytes_total", "flodni_readahead_stranded_partial_bytes",
		"flodni_playing_pumps", "flodni_pump_lead_limit_bytes",
		"go_goroutines", "go_memstats_heap_inuse_bytes", "go_memstats_sys_bytes", "go_gc_cycles_total",
		"go_memory_limit_bytes", "go_memory_used_bytes",
	} {
		if !strings.Contains(body, "# TYPE "+fam+" ") {
			t.Errorf("family %s missing", fam)
		}
	}
	// Every label value is present from the start.
	for _, want := range []string{
		`flodni_sessions_closed_total{outcome="dead_swarm"}`,
		`flodni_read_bytes_total{source="warmup_tail"}`,
		`flodni_dead_swarm_verdicts_total{reason="not_active",source="mount"}`,
		`flodni_warmup_evictions_total{window="tail"}`,
		`flodni_warmup_cold_reopen_total{previously_played="true"}`,
		`flodni_warmup_cold_reopen_total{previously_played="false"}`,
		`flodni_playback_starts_total`,
		`flodni_played_marks_total{source="webhook"}`,
		`flodni_played_marks_total{source="manual"}`,
		`flodni_stub_index_mismatch_total`,
		`flodni_torrent_idle_closes_total{confirmed="true"}`,
		`flodni_torrent_idle_closes_total{confirmed="false"}`,
		`flodni_torrent_reopens_total{confirmed="true"}`,
		`flodni_torrent_reopens_total{confirmed="false"}`,
		`flodni_read_stalls_total{confirmed="true",cause="seek",origin="evicted",role="primary"}`,
		`flodni_read_stalls_total{confirmed="true",cause="playback",origin="evicted",role="primary"}`,
		`flodni_read_stalls_total{confirmed="false",cause="seek",origin="evicted",role="primary"}`,
		`flodni_keepalive_releases_total{reason="stop"}`,
		`flodni_keepalive_releases_total{reason="ceiling"}`,
		`flodni_keepalive_evicted_total`,
		`flodni_reannounce_total{reason="starved",private="true"}`,
		`flodni_reannounce_total{reason="starved",private="false"}`,
		`flodni_private_torrents_early_announce{state="eligible"}`,
		`flodni_private_torrents_early_announce{state="ineligible"}`,
		`flodni_private_torrents_early_announce{state="unknown"}`,
		`flodni_tracker_tls_verify_failures_total{reason="unknown_authority"}`,
		`flodni_tracker_tls_verify_failures_total{reason="hostname"}`,
		`flodni_tracker_tls_verify_failures_total{reason="expired"}`,
		`flodni_tracker_tls_verify_failures_total{reason="other"}`,
		`flodni_engine_db_write_errors_total{op="set"}`,
		`flodni_engine_db_write_errors_total{op="rem"}`,
		`flodni_engine_db_write_errors_total{op="clear"}`,
		`flodni_keepalive_held_torrents`,
		`flodni_read_stalls_total{confirmed="false",cause="playback",origin="evicted",role="primary"}`,
		`flodni_unconfirmed_read_bytes_total`,
		`flodni_unconfirmed_read_sessions_total{outcome="unconfirmed"}`,
		`flodni_unconfirmed_read_sessions_total{outcome="confirmed_late"}`,
		`flodni_unconfirmed_read_refused_reads_total`,
		`flodni_unconfirmed_read_holds_total{result="lifted"}`,
		`flodni_unconfirmed_read_holds_total{result="refused"}`,
		`flodni_unconfirmed_read_confirmed_after_refusal_total`,
		`flodni_reader_budget_readahead_overshoot_bytes_total`,
		`flodni_reader_budget_attributed_fill_bytes_total`,
		`flodni_playback_webhooks_received_total{matched="true"}`,
		`flodni_playback_webhooks_received_total{matched="false"}`,
		`flodni_playback_webhook_match_rule_total{rule="basename"}`,
		`flodni_playback_webhook_match_rule_total{rule="path_map"}`,
		`flodni_playback_webhook_match_rule_total{rule="imdb"}`,
		`flodni_playback_webhook_match_rule_total{rule="fuzzy"}`,
		`flodni_playback_webhook_match_rule_total{rule="none"}`,
		`flodni_playback_webhook_last_timestamp_seconds{matched="true"}`,
		`flodni_playback_webhook_last_timestamp_seconds{matched="false"}`,
		`flodni_unconfirmed_read_last_session_timestamp_seconds`,
		`flodni_warning{name="no_play_webhook"}`,
		`flodni_warm_fills_total{trigger="mount",outcome="warmed"}`,
		`flodni_warm_fills_total{trigger="mount",outcome="cached"}`,
		`flodni_warm_policy_skipped_total{trigger="add"}`,
		`flodni_warm_policy_skipped_total{trigger="catchup"}`,
		`flodni_warm_policy_skipped_total{trigger="next"}`,
		`flodni_warm_policy_skipped_total{trigger="tail"}`,
		`flodni_engine_short_reads_total{path="stream"}`,
		`flodni_engine_short_reads_total{path="fetch"}`,
		`flodni_engine_short_read_repairs_total{result="repaired"}`,
		`flodni_engine_short_read_repairs_total{result="unfilled"}`,
		`flodni_sessions_open`,
		`flodni_engine_hedge_triggers_total`,
		`flodni_engine_peer_ejects_total{transport="tcp"}`,
		`flodni_engine_peer_ejects_total{transport="utp"}`,
		`flodni_engine_peer_churn_drops_total{transport="tcp"}`,
		`flodni_engine_peer_churn_drops_total{transport="utp"}`,
		`flodni_engine_gradient2_backoff_samples_total`,
		`flodni_readahead_evictions_total{reason="idle"}`,
		`flodni_readahead_evictions_total{reason="behind"}`,
		`flodni_readahead_evictions_total{reason="ahead"}`,
		`flodni_readahead_evictions_near_player_total`,
		`flodni_readahead_refetched_bytes_total`,
		`flodni_readahead_stranded_partial_bytes`,
		`flodni_playing_pumps`,
		`flodni_pump_lead_limit_bytes`,
		`flodni_warmup_head_fill_duration_seconds_sum`,
		`flodni_warmup_head_fill_duration_seconds_count`,
		`flodni_warmup_head_fill_duration_seconds_bucket{le="120"}`,
	} {
		if !strings.Contains(body, want+" ") {
			t.Errorf("series %s missing", want)
		}
	}
	for _, name := range []string{"flodni_warm_catchup_evictions_total", "flodni_warm_catchup_evicted_bytes_total"} {
		if !strings.Contains(body, "\n"+name+" 0\n") {
			t.Errorf("expected unlabelled %s at zero before any catch-up eviction", name)
		}
	}

	post := httptest.NewRecorder()
	handlePrometheus(post, httptest.NewRequest(http.MethodPost, "/metrics/prometheus", nil))
	if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST: status %d, Allow %q", post.Code, post.Header().Get("Allow"))
	}
}

func TestSessionClosedCountedPerOutcome(t *testing.T) {
	for _, tt := range []struct {
		outcome string
		setup   func(s *TTFFSession)
	}{
		{outcomeServed, func(s *TTFFSession) { s.recordRead(srcFetchBlock, time.Millisecond, 2<<20, 0) }},
		{outcomeProbe, func(s *TTFFSession) { s.recordRead(srcWarmupHead, time.Millisecond, 4096, 0) }},
		{outcomeUnserved, func(*TTFFSession) {}},
		{outcomeDeadSwarm, func(s *TTFFSession) { s.readFailed.Store(true) }},
	} {
		t.Run(tt.outcome, func(t *testing.T) {
			readabilityEnv(t, 0, false)
			before := closedCounts()
			s := newTestSession(time.Minute)
			tt.setup(s)
			s.closeSession()
			after := closedCounts()
			for _, o := range sessionOutcomes {
				want := before[o]
				if o == tt.outcome {
					want++
				}
				if after[o] != want {
					t.Errorf("%s: %d, want %d", o, after[o], want)
				}
			}
		})
	}
}

func closedCounts() map[string]int64 {
	out := map[string]int64{}
	for i, o := range sessionOutcomes {
		out[o] = sessionsClosedByOutcome[i].Load()
	}
	return out
}

func TestReadBytesCountedWithoutSession(t *testing.T) {
	resetSessionState(t)
	before := ttffStats.readBytes[srcWarmupTail].Load()
	ttffRead("/m/none.mkv", srcWarmupTail, time.Millisecond, 4096, 0, stallRoleSecond)
	ttffRead("/m/none.mkv", srcWarmupTail, time.Millisecond, 0, 0, stallRoleSecond) // a read of nothing adds none
	if got := ttffStats.readBytes[srcWarmupTail].Load() - before; got != 4096 {
		t.Fatalf("bytes +%d, want 4096", got)
	}
}

type failingStore struct{}

func (failingStore) RecordMetadataFailure(string, string, string, time.Time) error {
	return errors.New("disk full")
}
func (failingStore) RecordSwarmRead(string, time.Time) error         { return nil }
func (failingStore) ResetMetadataFailures(string) error              { return nil }
func (failingStore) RecordNotStored(string, string, time.Time) error { return nil }

func TestVerdictCountedWhenTheStoreFails(t *testing.T) {
	rec := newReachabilityRecorder(failingStore{}, flog.NewText(io.Discard))
	key := [2]string{failReasonNoPeers, failSourceMount}
	before := deadSwarmVerdictCounts()[key]
	rec(native.Outcome{Hash: rHash, Kind: native.OutcomeFailed, Reason: failReasonNoPeers, Source: failSourceMount})
	rec(native.Outcome{Hash: rHash, Kind: native.OutcomeSwarmRead}) // not a verdict
	if got := deadSwarmVerdictCounts()[key] - before; got != 1 {
		t.Fatalf("verdicts +%d, want 1", got)
	}
}

func TestWarmupFilesGaugeNeedsTheCache(t *testing.T) {
	prev := warmup.DiskWarmup
	t.Cleanup(func() { warmup.DiskWarmup = prev })

	warmup.DiskWarmup = nil
	if strings.Contains(scrape(t).Body.String(), "flodni_warmup_files") {
		t.Fatal("flodni_warmup_files present with the cache off")
	}
	warmup.DiskWarmup = &warmup.DiskWarmupCache{}
	body := scrape(t).Body.String()
	for _, want := range []string{`flodni_warmup_files{window="head"} 0`, `flodni_warmup_files{window="tail"} 0`} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %q", want)
		}
	}
}

// TestRuntimeAndProcessFamilyTypes pins the type line of each new family, the open
// sessions gauge against the same registry /api/sessions reads, and the descriptor
// gauge where /proc exists.
func TestRuntimeAndProcessFamilyTypes(t *testing.T) {
	body := scrape(t).Body.String()
	for fam, typ := range map[string]string{
		"flodni_engine_short_reads_total":         "counter",
		"flodni_engine_short_read_repairs_total":  "counter",
		"flodni_sessions_open":                    "gauge",
		"flodni_readahead_refetched_bytes_total":  "counter",
		"flodni_readahead_stranded_partial_bytes": "gauge",
		"go_goroutines":                           "gauge",
		"go_memstats_heap_inuse_bytes":            "gauge",
		"go_memstats_sys_bytes":                   "gauge",
		"go_memory_limit_bytes":                   "gauge",
		"go_memory_used_bytes":                    "gauge",
		"go_gc_cycles_total":                      "counter",
	} {
		if !strings.Contains(body, "# TYPE "+fam+" "+typ+"\n") {
			t.Errorf("%s is not declared as a %s", fam, typ)
		}
	}
	want := openSessionCount()
	if got := len(openSessionViews(time.Now())); got != want {
		t.Fatalf("open sessions: gauge counts %d, /api/sessions lists %d", want, got)
	}
	if _, err := os.Stat("/proc/self/fd"); err == nil {
		if !strings.Contains(body, "# TYPE process_open_fds gauge\n") {
			t.Error("process_open_fds missing where /proc exists")
		}
	} else if strings.Contains(body, "process_open_fds") {
		t.Error("process_open_fds exported without /proc")
	}
}

func TestGoMemoryProm(t *testing.T) {
	// This is process-wide. Keep the test serial and restore even on failure.
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	for _, tc := range []struct {
		limit int64
		want  string
	}{
		{2 << 30, "2147483648"},
		{math.MaxInt64, "0"},
	} {
		debug.SetMemoryLimit(tc.limit)
		var w promtext.Writer
		collectProcessProm(&w)
		if err := w.Err(); err != nil {
			t.Fatal(err)
		}
		body := string(w.Bytes())
		if !strings.Contains(body, "\ngo_memory_limit_bytes "+tc.want+"\n") {
			t.Errorf("missing effective Go limit %s in:\n%s", tc.want, body)
		}
		_, rest, found := strings.Cut(body, "\ngo_memory_used_bytes ")
		value, _, _ := strings.Cut(rest, "\n")
		if used, err := strconv.ParseUint(value, 10, 64); !found || err != nil || used == 0 {
			t.Errorf("missing positive Go memory usage in:\n%s", body)
		}
	}
}

func TestGoMemoryPromBounds(t *testing.T) {
	for _, tc := range []struct {
		released uint64
		want     string
	}{
		{0, "64"},
		{17, "47"},
		{64, "0"},
		{65, "0"},
	} {
		var w promtext.Writer
		m := runtime.MemStats{Sys: 64, HeapReleased: tc.released}
		collectGoMemoryProm(&w, &m, metrics.Value{}) // KindBad, no usable limit
		if err := w.Err(); err != nil {
			t.Fatal(err)
		}
		body := string(w.Bytes())
		if strings.Contains(body, "go_memory_limit_bytes") || !strings.Contains(body, "\ngo_memory_used_bytes "+tc.want+"\n") {
			t.Errorf("released %d, want usage %s and no limit in:\n%s", tc.released, tc.want, body)
		}
	}
}

// TestReaderBudgetSeriesValues pins the exposition of the four counters App holds for the
// unconfirmed-read budget and the playback webhook count.
func TestReaderBudgetSeriesValues(t *testing.T) {
	a := newTestApp(t)
	a.unconfirmedReadBytes.Store(1234)
	a.unconfirmedSessions[rbUnconfirmed].Store(3)
	a.unconfirmedSessions[rbConfirmedLate].Store(2)
	a.playbackWebhooksMatched.Store(7)
	a.playbackWebhooksUnmatched.Store(5)
	body := scrape(t).Body.String()
	for _, want := range []string{
		"flodni_unconfirmed_read_bytes_total 1234\n",
		"flodni_unconfirmed_read_sessions_total{outcome=\"unconfirmed\"} 3\n",
		"flodni_unconfirmed_read_sessions_total{outcome=\"confirmed_late\"} 2\n",
		"flodni_playback_webhooks_received_total{matched=\"true\"} 7\n",
		"flodni_playback_webhooks_received_total{matched=\"false\"} 5\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}

func TestWarmupRepairMetrics(t *testing.T) {
	var w promtext.Writer
	collectRepairProm(&w, warmup.RepairStats{
		Write: 1, Proof: 2, Identity: 3, Capacity: 4, Unavailable: 5, Cancelled: 6,
		Attempts: 7, Saved: 8, Failed: 9, Skipped: 10,
	})
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	const base = "flodni_warmup_repair_"
	names := []string{
		`unpersisted_total{reason="write"}`, `unpersisted_total{reason="proof"}`, `unpersisted_total{reason="identity"}`,
		`unpersisted_total{reason="capacity"}`, `unpersisted_total{reason="unavailable"}`, `unpersisted_total{reason="cancelled"}`,
		"retry_attempts_total", `retries_total{outcome="saved"}`, `retries_total{outcome="failed"}`, `retries_total{outcome="skipped"}`,
	}
	body := string(w.Bytes())
	if strings.Count(body, "\n"+base) != len(names) {
		t.Fatalf("unexpected series: %s", body)
	}
	prev := warmup.DiskWarmup
	t.Cleanup(func() { warmup.DiskWarmup = prev })
	warmup.DiskWarmup = nil
	empty := scrape(t).Body.String()
	for i, name := range names {
		if !strings.Contains(body, "\n"+base+name+" "+strconv.Itoa(i+1)+"\n") || !strings.Contains(empty, "\n"+base+name+" 0\n") {
			t.Errorf("missing or mislabelled %s", name)
		}
	}
}
