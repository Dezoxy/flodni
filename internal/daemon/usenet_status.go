package daemon

import (
	"net/http"
	"sync"
	"sync/atomic"

	"flodni/internal/promtext"
	"flodni/internal/usenet"
	"flodni/internal/usenet/retention"
)

// usenetRuntime is written once before the control server and mount start.
type usenetRuntime struct {
	checking     sync.Mutex
	schedule     *checkSchedule
	enabled      bool
	library      *usenet.Library
	reason       string
	detail       string
	connections  int
	catalogQuota int64
	retention    *retention.Report
	windowCache  usenetWindowCacheStatus
	windowStore  usenetWindowCacheStore
	windowWarmup usenetWindowWarmupStatus
}

type usenetStatus struct {
	Enabled         bool                     `json:"enabled"`
	Ready           bool                     `json:"ready"`
	ArchiveKeyReady bool                     `json:"archive_key_ready"`
	Degraded        bool                     `json:"degraded"`
	Reason          string                   `json:"reason,omitempty"`
	Connections     int                      `json:"connections"`
	Catalog         usenet.CatalogStatus     `json:"catalog"`
	WindowCache     usenetWindowCacheStatus  `json:"window_cache"`
	WindowWarmup    usenetWindowWarmupStatus `json:"window_warmup"`
}

type usenetWindowCacheStatus struct {
	Enabled    bool   `json:"enabled"`
	Ready      bool   `json:"ready"`
	Reason     string `json:"reason,omitempty"`
	UsedBytes  int64  `json:"used_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
	Hits       uint64 `json:"hits"`
	Misses     uint64 `json:"misses"`
	Writes     uint64 `json:"writes"`
	Refusals   uint64 `json:"refusals"`
	Evictions  uint64 `json:"evictions"`
	Corrupt    uint64 `json:"corrupt"`
}

func (u *usenetRuntime) status() usenetStatus {
	var catalog usenet.CatalogStatus
	if u != nil && u.library != nil {
		catalog = u.library.Status()
	}
	return u.statusWithCatalog(catalog)
}

func (u *usenetRuntime) statusWithCatalog(catalog usenet.CatalogStatus) usenetStatus {
	if u == nil {
		return usenetStatus{}
	}
	status := usenetStatus{
		Enabled: u.enabled, Ready: u.library != nil, Reason: u.reason,
		Connections: u.connections, Catalog: usenet.CatalogStatus{LimitBytes: u.catalogQuota},
		WindowCache: u.windowCache, WindowWarmup: u.windowWarmupStatus(),
	}
	if u.windowStore != nil {
		stats := u.windowStore.Stats()
		cache := &status.WindowCache
		cache.UsedBytes, cache.LimitBytes = stats.UsedBytes, stats.LimitBytes
		cache.Hits, cache.Misses, cache.Writes = stats.Hits, stats.Misses, stats.Writes
		cache.Refusals, cache.Evictions, cache.Corrupt = stats.Refusals, stats.Evictions, stats.Corrupt
	}
	if u.library != nil {
		status.Catalog = catalog
		status.ArchiveKeyReady = u.library.ArchiveKeyReady()
		switch {
		case status.Reason != "":
			// Preserve a startup reason if the clear catalog is available.
		case !status.Catalog.UsageKnown:
			status.Reason = "catalog_usage_unverified"
		case status.Catalog.Unloaded > 0:
			status.Reason = "catalog_load_limit"
		case status.Catalog.Locked > 0:
			status.Reason = "archive_catalog_locked"
		case status.Catalog.Invalid > 0:
			status.Reason = "invalid_manifests"
		case status.Catalog.Remnants > 0:
			status.Reason = "catalog_crash_remnants"
		case status.Catalog.UsedBytes >= status.Catalog.LimitBytes:
			status.Reason = "catalog_quota_reached"
		}
	}
	status.Degraded = status.Reason != ""
	return status
}

func (u *usenetRuntime) writeUnavailable(w http.ResponseWriter) {
	if u != nil && u.enabled {
		http.Error(w, "Usenet unavailable", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "Usenet disabled", http.StatusNotFound)
}

func (u *usenetRuntime) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, u.status())
}

// Process counters survive handle release. Only the FUSE demand path counts
// final failures, never individual retries, admission, or speculative fetches.
var usenetQuality struct {
	eio, timeout, seek, other                      atomic.Int64
	missing, providerTimeout, providerOther, local atomic.Int64
}

func countUsenetPlaybackFailure(err error) {
	switch usenet.PlaybackFailure(err) {
	case "article_missing":
		usenetQuality.missing.Add(1)
	case "provider_timeout":
		usenetQuality.providerTimeout.Add(1)
	case "provider_other":
		usenetQuality.providerOther.Add(1)
	default:
		usenetQuality.local.Add(1)
	}
}

func collectUsenetProm(w *promtext.Writer) {
	w.Counter("flodni_usenet_fuse_read_failures_total", "Failed Usenet demand reads by FUSE result.",
		promSample(usenetQuality.eio.Load(), lbl("reason", "eio")),
		promSample(usenetQuality.timeout.Load(), lbl("reason", "timeout")))
	w.Counter("flodni_usenet_fuse_read_stalls_total", "Successful Usenet demand reads over the stall threshold.",
		promSample(usenetQuality.seek.Load(), lbl("cause", "seek")),
		promSample(usenetQuality.other.Load(), lbl("cause", "other")))
	w.Counter("flodni_usenet_playback_failures_total", "Failed Usenet demand reads by underlying cause.",
		promSample(usenetQuality.missing.Load(), lbl("reason", "article_missing")),
		promSample(usenetQuality.providerTimeout.Load(), lbl("reason", "provider_timeout")),
		promSample(usenetQuality.providerOther.Load(), lbl("reason", "provider_other")),
		promSample(usenetQuality.local.Load(), lbl("reason", "local")))
	var u *usenetRuntime
	if app != nil {
		u = app.usenet
	}
	s := u.status()
	w.Gauge("flodni_usenet_enabled", "Whether Usenet is configured.", promSample(int64(boolToInt(s.Enabled))))
	w.Gauge("flodni_usenet_ready", "Whether the local Usenet catalog and provider configuration are ready.", promSample(int64(boolToInt(s.Ready))))
	w.Gauge("flodni_usenet_degraded", "Whether Usenet has a startup, catalog or quota issue.", promSample(int64(boolToInt(s.Degraded))))
	w.Gauge("flodni_usenet_catalog_releases", "Valid Usenet catalog releases.", promSample(s.Catalog.Releases))
	w.Gauge("flodni_usenet_catalog_invalid_manifests", "Invalid Usenet manifest entries skipped on startup.", promSample(s.Catalog.Invalid))
	w.Gauge("flodni_usenet_catalog_unloaded_manifests", "Usenet manifest entries left unopened at the absolute startup limit.", promSample(s.Catalog.Unloaded))
	w.Gauge("flodni_usenet_catalog_crash_remnants", "Usenet catalog temporary names found on startup.", promSample(s.Catalog.Remnants))
	w.Gauge("flodni_usenet_catalog_used_bytes", "Known bytes in regular Usenet manifest files and temporary remnants.", promSample(s.Catalog.UsedBytes))
	w.Gauge("flodni_usenet_catalog_limit_bytes", "Configured Usenet catalog byte limit.", promSample(s.Catalog.LimitBytes))
	cache := s.WindowCache
	w.Gauge("flodni_usenet_window_cache_enabled", "Whether the Usenet window cache has a configured quota.", promSample(int64(boolToInt(cache.Enabled))))
	w.Gauge("flodni_usenet_window_cache_ready", "Whether the Usenet window cache opened at startup.", promSample(int64(boolToInt(cache.Ready))))
	w.Gauge("flodni_usenet_window_cache_used_bytes", "Allocated Usenet window cache bytes.", promSample(cache.UsedBytes))
	w.Gauge("flodni_usenet_window_cache_limit_bytes", "Effective Usenet window cache byte limit.", promSample(cache.LimitBytes))
	w.Counter("flodni_usenet_window_cache_hits_total", "Usenet window cache lookups served from disk or memory.", promtext.Sample{Value: float64(cache.Hits)})
	w.Counter("flodni_usenet_window_cache_misses_total", "Usenet window cache lookups without a usable record.", promtext.Sample{Value: float64(cache.Misses)})
	w.Counter("flodni_usenet_window_cache_writes_total", "Usenet window cache records stored.", promtext.Sample{Value: float64(cache.Writes)})
	w.Counter("flodni_usenet_window_cache_refusals_total", "Usenet window cache saves that were declined or failed.", promtext.Sample{Value: float64(cache.Refusals)})
	w.Counter("flodni_usenet_window_cache_evictions_total", "Usenet window cache records evicted by the store.", promtext.Sample{Value: float64(cache.Evictions)})
	w.Counter("flodni_usenet_window_cache_corrupt_total", "Usenet window cache records rejected as corrupt.", promtext.Sample{Value: float64(cache.Corrupt)})
	collectUsenetWindowWarmupProm(w, s.WindowWarmup)
	var schedule *checkSchedule
	if u != nil {
		schedule = u.schedule
	}
	collectScheduleProm(w, schedule)
}
