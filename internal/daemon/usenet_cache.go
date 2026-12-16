package daemon

import (
	"context"
	"math"
	"path/filepath"
	"time"

	"flodni/internal/config"
	"flodni/internal/usenet"
	"flodni/internal/usenetcache"
	"flodni/internal/warmup"
)

const windowCacheStartupTimeout = 3 * time.Second

type usenetWindowCacheStore interface {
	usenet.WindowStore
	Stats() usenetcache.Stats
	Close() error
}

type usenetWindowCacheStartup struct {
	status usenetWindowCacheStatus
	store  usenetWindowCacheStore
}

func (u *usenetRuntime) openWindowCache(cfg *config.Config, state string, volume warmup.AllocationSnapshot, guard *warmup.AllocationGuard) {
	startupCfg := *cfg
	initial := windowCacheQuotaStatus(startupCfg.UsenetCacheQuotaMiB)
	u.windowCache = initial
	if !initial.Enabled || initial.Reason != "" {
		return
	}
	// The library publishes only releases it has validated and can read. A
	// catalog warning for a different release need not disable their cache.
	libraryReady := u.library != nil
	ctx, cancel := context.WithTimeout(context.Background(), windowCacheStartupTimeout)
	defer cancel()
	result := awaitUsenetWindowCacheStartup(ctx, initial.LimitBytes, func() usenetWindowCacheStartup {
		status := checkUsenetWindowCacheStartup(initial, startupCfg, state, libraryReady, volume)
		if status.Reason != "" || ctx.Err() != nil {
			return usenetWindowCacheStartup{status: status}
		}
		store, err := usenetcache.Open(filepath.Clean(startupCfg.WarmupDir), status.LimitBytes, guard)
		if err != nil {
			status.Reason = "storage_unavailable"
			return usenetWindowCacheStartup{status: status}
		}
		status.Ready = true
		return usenetWindowCacheStartup{store: store, status: status}
	})
	u.windowCache, u.windowStore = result.status, result.store
	if u.windowStore != nil {
		u.library.SetWindowStore(u.windowStore)
	}
}

// A single worker owns any late result. An unbuffered handoff leaves the store
// with that worker if startup has continued without it.
func awaitUsenetWindowCacheStartup(ctx context.Context, quotaBytes int64, open func() usenetWindowCacheStartup) usenetWindowCacheStartup {
	done := make(chan usenetWindowCacheStartup)
	go func() {
		if ctx.Err() != nil {
			return
		}
		result := open()
		select {
		case done <- result:
		case <-ctx.Done():
			discardUsenetWindowCache(result.store)
		}
	}()
	select {
	case result := <-done:
		if ctx.Err() == nil {
			return result
		}
		go discardUsenetWindowCache(result.store)
	case <-ctx.Done():
	}
	return usenetWindowCacheStartup{status: usenetWindowCacheStatus{
		Enabled: true, LimitBytes: quotaBytes, Reason: "startup_timeout",
	}}
}

func discardUsenetWindowCache(store usenetWindowCacheStore) {
	if store != nil {
		// Stop accepting jobs even when the kernel is still completing an operation.
		_ = store.Close()
	}
}

func windowCacheQuotaStatus(quota int64) usenetWindowCacheStatus {
	const mib = 1 << 20
	if quota == 0 {
		return usenetWindowCacheStatus{}
	}
	result := usenetWindowCacheStatus{Enabled: true}
	if quota < 0 || quota > math.MaxInt64/mib {
		result.Reason = "invalid_quota"
		return result
	}
	result.LimitBytes = quota * mib
	return result
}

func checkUsenetWindowCacheStartup(status usenetWindowCacheStatus, cfg config.Config, state string, libraryReady bool, volume warmup.AllocationSnapshot) usenetWindowCacheStatus {
	if !status.Enabled || status.Reason != "" {
		return status
	}
	index := cfg.WarmupDir
	switch {
	case !libraryReady:
		status.Reason = "usenet_unavailable"
	case !volume.Available:
		status.Reason = "volume_unavailable"
	case status.LimitBytes > volume.MediaLimitBytes()-warmup.DiskQuotaBytes(cfg.DiskWarmupQuotaGB):
		status.Reason = "quota_exceeds_media_allowance"
	case !filepath.IsAbs(index) || !disjointUsenetPaths(cfg.PhysicalSourcePath, index) || !disjointUsenetPaths(state, index):
		status.Reason = "unsafe_path"
	}
	return status
}

func disjointUsenetPaths(a, b string) bool {
	return a != "" && b != "" && outsideUsenetSource(a, b) && outsideUsenetSource(b, a)
}

func (u *usenetRuntime) closeWindowCache() {
	if u.windowStore == nil {
		return
	}
	if err := u.windowStore.Close(); err != nil {
		logger.Warn("[Usenet] could not close the window cache")
	}
}
