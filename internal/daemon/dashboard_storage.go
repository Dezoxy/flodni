package daemon

import (
	"time"

	"flodni/internal/gostorm/torr/storage/torrstor"
	"flodni/internal/usenet"
	"flodni/internal/usenet/retention"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

// Keep the viewer fields explicit. Operator status also carries diagnostics
// and strings that must never reach this endpoint.
type dashboardCache struct {
	Enabled         bool            `json:"enabled"`
	Ready           bool            `json:"ready"`
	Degraded        bool            `json:"degraded"`
	TrackedBytes    *int64          `json:"tracked_bytes"`
	LimitBytes      int64           `json:"limit_bytes"`
	Heads           int64           `json:"heads"`
	Tails           int64           `json:"tails"`
	EvictedHeads    int64           `json:"evicted_heads"`
	EvictedTails    int64           `json:"evicted_tails"`
	UnverifiedDrops int64           `json:"unverified_drops"`
	WriteQueueDrops int64           `json:"write_queue_drops"`
	Queued          int             `json:"queued"`
	Paused          bool            `json:"paused"`
	Warmed          int64           `json:"warmed"`
	Failed          int64           `json:"failed"`
	NoRoom          int64           `json:"no_room"`
	Volume          dashboardVolume `json:"volume"`

	Filesystem *dashboardFilesystem `json:"filesystem,omitempty"`
}

type dashboardVolume struct {
	Enabled         bool   `json:"enabled"`
	StartupVerified bool   `json:"startup_verified"`
	UsedBytes       *int64 `json:"used_bytes"` // The guard does not measure managed cache usage.
	LimitBytes      int64  `json:"limit_bytes"`
	ReservedBytes   int64  `json:"reserved_bytes"`
	Refusals        uint64 `json:"refusals"`
}

func summarizeCache(start warmup.StartInfo, work warmer.Stats) *dashboardCache {
	v, ok := app.cacheVolume.TryCounters()
	if !ok {
		return nil
	}
	d := warmup.DiskWarmup
	enabled := d != nil || start.LegacyRequested || v.Enabled || gc().WarmupDir != ""
	out := &dashboardCache{
		Enabled: enabled, Ready: d != nil, Degraded: enabled && d == nil,
		Volume: dashboardVolume{
			Enabled: v.Enabled, StartupVerified: v.StartupVerified,
			LimitBytes: v.LimitBytes, ReservedBytes: v.ReservedBytes, Refusals: v.Refusals,
		},
	}
	if v.StartupVerified {
		out.Filesystem = cacheFilesystem.snapshot(time.Now())
	}
	if !enabled {
		return out
	}
	st := warmup.CounterStats()
	out.LimitBytes = st.QuotaBytes
	if d == nil {
		return out
	}
	tracked := d.TrackedBytes()
	out.TrackedBytes = &tracked
	out.Heads, out.Tails = d.WarmCounts()
	out.EvictedHeads, out.EvictedTails = st.EvictedHeads, st.EvictedTails
	out.UnverifiedDrops, out.WriteQueueDrops = warmup.UnverifiedDrops(), st.WriteQueueDrops
	out.Queued, out.Paused = work.QueueFiles, work.Paused
	out.Warmed = work.Fills[warmer.OutcomeWarmed]
	out.Failed = work.Fills[warmer.OutcomeFailed]
	out.NoRoom = work.Fills[warmer.OutcomeNoRoom]
	return out
}

type dashboardUsenet struct {
	Enabled      bool                  `json:"enabled"`
	Ready        bool                  `json:"ready"`
	Degraded     bool                  `json:"degraded"`
	Connections  int                   `json:"connections"` // configured limit
	Catalog      dashboardCatalog      `json:"catalog"`
	Retirement   dashboardRetirement   `json:"retirement,omitzero"`
	WindowCache  dashboardWindowCache  `json:"window_cache"`
	WindowWarmup dashboardWindowWarmup `json:"window_warmup"`
}

type dashboardRetirement struct {
	AgeSeconds int64                    `json:"age_seconds"`
	Mode       string                   `json:"mode"`
	Status     string                   `json:"status"`
	Stats      dashboardRetirementStats `json:"stats,omitzero"`
}

type dashboardRetirementTotal struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

type dashboardRetirementStats struct {
	GraceDays         int                      `json:"grace_days"`
	QuotaBytes        int64                    `json:"quota_bytes"`
	Active            dashboardRetirementTotal `json:"active"`
	Referenced        dashboardRetirementTotal `json:"referenced"`
	Unlinked          dashboardRetirementTotal `json:"unlinked"`
	Eligible          dashboardRetirementTotal `json:"eligible"`
	Quarantined       dashboardRetirementTotal `json:"quarantined"`
	Moved             dashboardRetirementTotal `json:"moved"`
	Restored          dashboardRetirementTotal `json:"restored"`
	GrowthBytesPerDay *int64                   `json:"growth_bytes_per_day"`
	DaysToQuota       *int64                   `json:"days_to_quota"`
}

// Project only the immutable report loaded at startup. An unsuccessful
// inventory cannot establish even a zero count.
func summarizeRetirement(r *retention.Report, now time.Time) dashboardRetirement {
	if r == nil || !r.Valid() || r.Mode == "preview" || r.AsOf.After(now) {
		return dashboardRetirement{}
	}
	out := dashboardRetirement{
		AgeSeconds: int64(now.Sub(r.AsOf) / time.Second), Mode: r.Mode, Status: r.Status,
	}
	if r.Status == "ok" {
		out.Stats = dashboardRetirementStats{
			GraceDays: r.GraceDays, QuotaBytes: r.QuotaBytes,
			Active: dashboardRetirementTotal(r.Active), Referenced: dashboardRetirementTotal(r.Referenced),
			Unlinked: dashboardRetirementTotal(r.Unlinked), Eligible: dashboardRetirementTotal(r.Eligible),
			Quarantined: dashboardRetirementTotal(r.Quarantined), Moved: dashboardRetirementTotal(r.Moved),
			Restored:          dashboardRetirementTotal(r.Restored),
			GrowthBytesPerDay: r.GrowthBytesPerDay, DaysToQuota: r.DaysToQuota,
		}
	}
	return out
}

type dashboardCatalog struct {
	UsageKnown bool   `json:"usage_known"`
	UsedBytes  *int64 `json:"used_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
	Releases   int64  `json:"releases"`
	Invalid    int64  `json:"invalid"`
	Locked     int64  `json:"locked"`
	Unloaded   int64  `json:"unloaded"`
	Remnants   int64  `json:"remnants"`
}

type dashboardWindowCache struct {
	Enabled    bool   `json:"enabled"`
	Ready      bool   `json:"ready"`
	UsedBytes  *int64 `json:"used_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
	Hits       uint64 `json:"hits"`
	Misses     uint64 `json:"misses"`
	Writes     uint64 `json:"writes"`
	Refusals   uint64 `json:"refusals"`
	Evictions  uint64 `json:"evictions"`
	Corrupt    uint64 `json:"corrupt"`
}

type dashboardWindowWarmup struct {
	Enabled        bool   `json:"enabled"`
	Ready          bool   `json:"ready"`
	Queued         int64  `json:"queued"`
	Inflight       bool   `json:"inflight"`
	Paused         bool   `json:"paused"`
	Enqueued       uint64 `json:"enqueued"`
	Dropped        uint64 `json:"dropped"`
	Completed      uint64 `json:"completed"`
	Skipped        uint64 `json:"skipped"`
	Failed         uint64 `json:"failed"`
	Pauses         uint64 `json:"pauses"`
	Canceled       uint64 `json:"canceled"`
	FetchStarts    uint64 `json:"fetch_starts"`
	EstimatedBytes uint64 `json:"estimated_bytes"`
	FetchedBytes   uint64 `json:"fetched_bytes"`
}

func summarizeUsenet() *dashboardUsenet {
	u := app.usenet
	var catalog usenet.CatalogStatus
	if u != nil && u.library != nil {
		var ok bool
		catalog, ok = u.library.TryStatus()
		if !ok {
			return nil
		}
	}
	s := u.statusWithCatalog(catalog)
	c, w, job := s.Catalog, s.WindowCache, s.WindowWarmup
	out := &dashboardUsenet{
		Enabled: s.Enabled, Ready: s.Ready, Degraded: s.Degraded, Connections: s.Connections,
		Catalog: dashboardCatalog{
			UsageKnown: c.UsageKnown, LimitBytes: c.LimitBytes,
			Releases: c.Releases, Invalid: c.Invalid, Locked: c.Locked,
			Unloaded: c.Unloaded, Remnants: c.Remnants,
		},
		WindowCache: dashboardWindowCache{
			Enabled: w.Enabled, Ready: w.Ready, LimitBytes: w.LimitBytes,
			Hits: w.Hits, Misses: w.Misses, Writes: w.Writes,
			Refusals: w.Refusals, Evictions: w.Evictions, Corrupt: w.Corrupt,
		},
		WindowWarmup: dashboardWindowWarmup{
			Enabled: job.Enabled, Ready: job.Ready, Queued: job.Queued,
			Inflight: job.Inflight, Paused: job.Paused, Enqueued: job.Enqueued,
			Dropped: job.Dropped, Completed: job.Completed, Skipped: job.Skipped,
			Failed: job.Failed, Pauses: job.Pauses, Canceled: job.Canceled,
			FetchStarts: job.FetchStarts, EstimatedBytes: job.EstimatedBytes, FetchedBytes: job.FetchedBytes,
		},
	}
	if c.UsageKnown {
		out.Catalog.UsedBytes = &c.UsedBytes
	}
	if s.Enabled && s.Ready {
		out.Retirement = summarizeRetirement(u.retention, time.Now())
	}
	if w.Ready {
		out.WindowCache.UsedBytes = &w.UsedBytes
	}
	return out
}

func safeDashboardCounts(values map[string]int64) map[string]int64 {
	for _, n := range values {
		if n < 0 || n > maxEngineInteger {
			return nil
		}
	}
	return values
}

func summarizeIntegrity() map[string]int64 {
	st := torrstor.PieceFailureCounts()
	return safeDashboardCounts(map[string]int64{
		"failures":                  st.Failures,
		"repeats":                   st.Repeats,
		"failures_after_completion": st.AfterCompletion,
		"completions_after_failure": st.Completions,
		"file_spans":                pieceFailureSpans.Load(),
		"unmapped":                  pieceFailuresUnmapped.Load(),
		"fuse_read_overlaps":        pieceReadOverlaps.Load(),
		"incomplete_scans":          pieceIncompleteScans.Load(),
		"pump_invalidations":        piecePumpInvalidations.Load(),
		"ram_chunks_dropped":        pieceChunksDropped.Load(),
	})
}

func summarizeWarmupOutcomes(st warmer.Stats) map[string]int64 {
	return safeDashboardCounts(map[string]int64{
		"timeouts":           st.Fills[warmer.OutcomeFailed],
		"wake_errors":        st.Fills[warmer.OutcomeWakeError],
		"lost":               st.Fills[warmer.OutcomeLost],
		"write_failed":       st.Fills[warmer.OutcomeWriteFailed],
		"index_mismatch":     st.Fills[warmer.OutcomeIndexMismatch],
		"no_room":            st.Fills[warmer.OutcomeNoRoom],
		"dropped_queue_full": st.Fills[warmer.OutcomeDroppedQueueFull],
		"retries_scheduled":  st.RetriesScheduled,
		"retries_started":    st.RetriesStarted,
		"retries_exhausted":  st.RetriesExhausted,
	})
}
