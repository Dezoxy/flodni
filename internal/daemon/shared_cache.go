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
	sharedCacheMargin  = 32 << 20
	sharedCacheChunk   = 256 << 20
)

type cacheShare struct {
	base, limit, used int64
	window            int64
	resize            func(limit int64, reclaim bool) bool
}

// Catch-up admits both windows together. The tail can start up to 4095
// bytes earlier for alignment and its final block is charged in full.
// If even the entire base quota is insufficient, keep all of it.
func torrentWindowBytes(head, tail, base int64) int64 {
	const block = 4 << 10
	if head <= 0 || tail <= 0 || head > base-block || tail > base-block-head {
		return base
	}
	return head + tail + block
}

func (s cacheShare) low() int64  { return max(sharedCacheLow, s.window) }
func (s cacheShare) high() int64 { return s.low() + sharedCacheMargin }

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
	// InitDiskWarmup has already resolved omitted sizes to runtime defaults.
	window := torrentWindowBytes(warmup.FileSize, warmup.TailWarmupSize, torrent)
	var retryAfter time.Time
	t := cacheShare{base: torrent, window: window, resize: func(limit int64, reclaim bool) bool {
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
	if freeA >= 0 && (freeB < 0 || freeA > a.low() || (freeB <= b.low() && b.limit < b.base)) {
		a, b = b, a
		freeA, freeB = freeB, freeA
	}
	if spare := total - a.limit - b.limit; spare > 0 {
		// A refused expansion after a successful shrink leaves a gap.
		// Recover from observed limits, never from an assumed rollback.
		if freeA > a.low() && a.limit >= a.base {
			a = b
		}
		a.resize(a.limit+spare, false)
		return
	}
	if freeA > a.low() {
		return
	}

	// Restore existing occupancy in one transfer when possible. A fresh
	// loan leaves the donor headroom. It must never require eviction.
	amount := min(sharedCacheChunk, freeB-b.high())
	if freeA < 0 {
		if -freeA > freeB {
			return // both inventories no longer fit, leave eviction to normal writes
		}
		// Cover existing records even when there is no spare headroom,
		// retaining both a useful minimum quota and room for one torrent
		// pair even if the donor already holds records on restart.
		headroom := max(0, freeB+freeA-b.high())
		amount = -freeA + min(headroom, a.high())
		amount = min(amount, b.limit-min(b.high(), b.base), freeB-b.window)
		if amount <= 0 {
			return
		}
	}
	reclaim := false
	if amount <= 0 && idle && b.limit > b.base && freeB >= 0 {
		// Return only the borrowed quota needed to restore headroom.
		amount = min(b.limit-b.base, a.high()-freeA)
		reclaim = amount > freeB
	}
	if amount > 0 && b.resize(b.limit-amount, reclaim) {
		a.resize(a.limit+amount, false)
	}
}
