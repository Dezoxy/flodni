package daemon

import (
	"sync"
	"time"

	"flodni/internal/config"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

const (
	sharedCacheReserve = 2 << 30
	sharedCacheLow     = 32 << 20
	sharedCacheHigh    = 64 << 20
	sharedCacheChunk   = 256 << 20
)

type cacheShare struct {
	base, limit, used int64
	resize            func(limit int64, reclaim bool) bool
}

func sharedCacheFits(volume warmup.AllocationSnapshot, torrent, usenet int64) bool {
	return volume.Enabled && volume.Available && volume.LimitBytes > sharedCacheReserve &&
		torrent > 0 && usenet > 0 && torrent <= volume.LimitBytes-sharedCacheReserve-usenet
}

// A Usenet handle can still be playing between demand reads.
func sharedCacheBusy() bool {
	total, _ := liveUsenetSessions(0)
	return total > 0 || usenetWarmupBusy()
}

// startSharedCache is the only writer of both quotas. Each cache serializes
// its own resize with its writes. The controller never holds both locks.
func startSharedCache(cfg *config.Config, volume warmup.AllocationSnapshot, store usenetWindowCacheStore, w *warmer.Warmer) func() {
	if !cfg.DynamicCacheQuota {
		return func() {}
	}
	u, ok := store.(interface {
		SetSharedQuota(int64, bool, func() bool) bool
	})
	d := warmup.DiskWarmup
	torrent := warmup.DiskQuotaBytes(cfg.DiskWarmupQuotaGB)
	usenet := windowCacheQuotaStatus(cfg.UsenetCacheQuotaMiB).LimitBytes
	if !ok || d == nil || w == nil || cfg.DiskWarmupQuotaGB <= 0 || !sharedCacheFits(volume, torrent, usenet) {
		logger.Warn("[DiskWarmup] Dynamic quotas unavailable. Keeping configured cache limits")
		return func() {}
	}

	logger.Info("[DiskWarmup] Dynamic quotas enabled", "torrent_base_bytes", torrent, "usenet_base_bytes", usenet)
	var retryAfter time.Time
	t := cacheShare{base: torrent, resize: func(limit int64, reclaim bool) bool {
		// Avoid scanning the whole index with no usable play history or
		// repeatedly walking it when all remaining candidates are protected.
		if reclaim && (time.Now().Before(retryAfter) || !gc().WarmCatchupEvictNeverPlayed ||
			fileStates.WarmPolicy() != warmup.EvictNeverPlayed || sharedCacheBusy()) {
			return false
		}
		ok := d.SetSharedQuota(limit, reclaim, w.ProtectSharedCache)
		if reclaim && !ok {
			retryAfter = time.Now().Add(time.Minute)
		}
		return ok
	}}
	n := cacheShare{base: usenet, resize: func(limit int64, reclaim bool) bool {
		return u.SetSharedQuota(limit, reclaim, sharedCacheBusy)
	}}
	step := func(idle bool) {
		stats := store.Stats()
		t.limit, t.used = d.QuotaBytes(), d.TrackedBytes()
		n.limit, n.used = stats.LimitBytes, stats.UsedBytes
		balanceSharedCache(t, n, idle)
	}

	// Honor borrowed windows found on restart before the first normal tick.
	step(false)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				step(!warmPolicyUnavailable.Load() && !sharedCacheBusy())
			}
		}
	}()
	return sync.OnceFunc(func() { close(stop); <-done })
}

// balanceSharedCache applies at most one transfer. Restore an over-limit
// inventory first, then prefer the lender when both are under pressure.
// Hysteresis lets the donor grow without asking for the same space back.
func balanceSharedCache(a, b cacheShare, idle bool) {
	total := a.base + b.base // checked by sharedCacheFits
	if a.used < 0 || b.used < 0 || a.limit <= 0 || b.limit <= 0 || a.limit > total-b.limit {
		return
	}
	freeA, freeB := a.limit-a.used, b.limit-b.used
	if freeA >= 0 && (freeB < 0 || freeA > sharedCacheLow || (freeB <= sharedCacheLow && b.limit < b.base)) {
		a, b = b, a
		freeA, freeB = freeB, freeA
	}
	if spare := total - a.limit - b.limit; spare > 0 {
		// A refused expansion after a successful shrink leaves a gap.
		// Recover from observed limits, never from an assumed rollback.
		if freeA > sharedCacheLow && a.limit >= a.base {
			a = b
		}
		a.resize(a.limit+spare, false)
		return
	}
	if freeA > sharedCacheLow {
		return
	}

	// Restore existing occupancy in one transfer when possible. A fresh
	// loan leaves the donor headroom. It must never require eviction.
	amount := min(sharedCacheChunk, freeB-sharedCacheHigh)
	if freeA < 0 {
		if -freeA > freeB {
			return // both inventories no longer fit, leave eviction to normal writes
		}
		// Cover existing records even when there is no spare headroom,
		// but never push the other cache below a useful minimum limit.
		amount = max(-freeA, min(freeB-sharedCacheHigh, sharedCacheHigh-freeA))
		amount = min(amount, b.limit-min(sharedCacheHigh, b.base))
		if amount <= 0 {
			return
		}
	}
	reclaim := false
	if amount <= 0 && idle && b.limit > b.base && freeB >= 0 {
		// Return only the borrowed quota needed to restore headroom.
		amount = min(b.limit-b.base, sharedCacheHigh-freeA)
		reclaim = amount > freeB
	}
	if amount > 0 && b.resize(b.limit-amount, reclaim) {
		a.resize(a.limit+amount, false)
	}
}
