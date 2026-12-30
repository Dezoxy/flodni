package daemon

import (
	"flodni/internal/promtext"
	"flodni/internal/readahead"
	"flodni/internal/rolling"
)

// Keep the per-path breakdown inside Core. Both the read-scoped dashboard
// and Prometheus consume only these fixed, process-wide fields.
type dashboardProtection struct {
	Protected  int64 `json:"protected_bytes"`
	Additional int64 `json:"additional_bytes"`
	Positions  int64 `json:"positions"`
	Evictions  int64 `json:"protected_evictions"`
	Fills      int64 `json:"secondary_fills"`
	Preserved  int64 `json:"stops_preserved"`
}

type dashboardRolling struct {
	Enabled       bool  `json:"enabled"`
	Ready         bool  `json:"ready"`
	WritesBlocked bool  `json:"writes_blocked"`
	Limit         int64 `json:"limit_bytes"`
	FileLimit     int64 `json:"file_limit_bytes"`
	WriteLimit    int64 `json:"write_limit_bytes_24h"`
	Used          int64 `json:"used_bytes"`
	Pending       int64 `json:"pending_bytes"`
	Written       int64 `json:"written_bytes_24h"`
	HitBytes      int64 `json:"hit_bytes"`
	Misses        int64 `json:"misses"`
	Saved         int64 `json:"saved_bytes"`
	Skipped       int64 `json:"skipped_bytes"`
	Errors        int64 `json:"errors"`
}

func summarizeCachePolicy() (*dashboardProtection, *dashboardRolling) {
	cfg := gc()
	var p readahead.ProtectionStats
	if cfg != nil {
		p = raCache.PlaybackProtection()
	}
	r, ready := rollingStats()
	return &dashboardProtection{
		Protected: p.ProtectedBytes, Additional: max(0, p.PayloadBytes-p.ProtectedBytes),
		Positions: p.Positions, Evictions: p.ProtectedEvictions, Fills: multiViewerFills.Load(), Preserved: multiViewerStopsPreserved.Load(),
	}, &dashboardRolling{
		Enabled: cfg != nil && cfg.RollingCacheDir != "", Ready: ready, WritesBlocked: r.WritesBlocked,
		Limit: rolling.TotalBytes, FileLimit: rolling.FileBytes, WriteLimit: rolling.DailyBytes,
		Used: r.UsedBytes, Pending: r.PendingBytes, Written: r.WrittenBytes24h,
		HitBytes: r.HitsBytes, Misses: r.Misses, Saved: r.SavedBytes, Skipped: r.SkippedBytes, Errors: r.Errors,
	}
}

func collectCachePolicyProm(w *promtext.Writer) {
	p, r := summarizeCachePolicy()
	w.Gauge("flodni_readahead_protected_bytes", "Contiguous unread RAM bytes protected across playback positions, counting overlap once.", promSample(p.Protected))
	w.Gauge("flodni_readahead_additional_bytes", "Read-ahead payload bytes outside protected playback ranges.", promSample(p.Additional))
	w.Gauge("flodni_readahead_playback_positions", "Distinct playback offsets on resident paths.", promSample(p.Positions))
	w.Counter("flodni_readahead_protected_evictions_total", "Budget evictions of chunks overlapping protected playback ranges.", promSample(p.Evictions))
	w.Counter("flodni_readahead_secondary_fills_total", "Read-ahead fills for secondary playback positions.", promSample(p.Fills))
	w.Counter("flodni_readahead_stops_preserved_total", "Stop events that kept playback active for another viewer.", promSample(p.Preserved))
	w.Gauge("flodni_rolling_cache_enabled", "One when the rolling playback cache is configured.", promSample(int64(boolToInt(r.Enabled))))
	w.Gauge("flodni_rolling_cache_ready", "One when the rolling playback store is open.", promSample(int64(boolToInt(r.Ready))))
	w.Gauge("flodni_rolling_cache_writes_blocked", "One when write history failed and the open rolling store can only serve existing reads.", promSample(int64(boolToInt(r.WritesBlocked))))
	w.Gauge("flodni_rolling_cache_limit_bytes", "Rolling cache shared payload limit.", promSample(r.Limit))
	w.Gauge("flodni_rolling_cache_file_limit_bytes", "Rolling cache payload limit per active file.", promSample(r.FileLimit))
	w.Gauge("flodni_rolling_cache_write_limit_bytes_24h", "Rolling cache payload write limit per 24 hours.", promSample(r.WriteLimit))
	w.Gauge("flodni_rolling_cache_used_bytes", "Published rolling cache payload bytes.", promSample(r.Used))
	w.Gauge("flodni_rolling_cache_pending_bytes", "Payload bytes queued or being verified and written.", promSample(r.Pending))
	w.Gauge("flodni_rolling_cache_written_bytes_24h", "Payload writes charged against the rolling 24-hour limit, rounded conservatively.", promSample(r.Written))
	w.Counter("flodni_rolling_cache_hit_bytes_total", "Bytes successfully read and checked from the rolling cache.", promSample(r.HitBytes))
	w.Counter("flodni_rolling_cache_misses_total", "Rolling cache reads without a complete checked hit.", promSample(r.Misses))
	w.Counter("flodni_rolling_cache_saved_bytes_total", "Verified unread bytes published to the rolling cache.", promSample(r.Saved))
	w.Counter("flodni_rolling_cache_skipped_bytes_total", "Offered bytes that did not reach publication.", promSample(r.Skipped))
	w.Counter("flodni_rolling_cache_errors_total", "Rolling store IO, history or payload check failures.", promSample(r.Errors))
}
