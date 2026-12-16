package daemon

import (
	"flodni/internal/promtext"
	"flodni/internal/usenet"
)

type usenetWindowWarmupStatus struct {
	Enabled bool   `json:"enabled"`
	Ready   bool   `json:"ready"`
	Reason  string `json:"reason,omitempty"`
	usenet.WindowWarmStats
}

func usenetWarmupBusy() bool {
	// Use the current registry instead of the cached answer used by torrent
	// warmers. A newly started stream must interrupt Usenet maintenance promptly.
	return fuseReadInFlight() || computePlaybackOpen()
}

func (u *usenetRuntime) startWindowWarmup(enabled bool) {
	if !enabled {
		return
	}
	u.windowWarmup.Enabled = true
	switch {
	case !u.windowCache.Ready || u.windowStore == nil || u.library == nil:
		u.windowWarmup.Reason = "cache_unavailable"
	case !u.library.StartWindowWarmup(usenetWarmupBusy):
		u.windowWarmup.Reason = "worker_unavailable"
	default:
		u.windowWarmup.Ready = true
	}
}

func (u *usenetRuntime) stopWindowWarmup() {
	if u.windowWarmup.Ready {
		u.library.StopWindowWarmup()
	}
}

func (u *usenetRuntime) windowWarmupStatus() usenetWindowWarmupStatus {
	status := u.windowWarmup
	if u.enabled && !status.Enabled {
		status.Reason = "disabled"
	}
	if status.Ready {
		status.WindowWarmStats = u.library.WindowWarmStats()
	}
	return status
}

func collectUsenetWindowWarmupProm(w *promtext.Writer, status usenetWindowWarmupStatus) {
	const prefix = "flodni_usenet_window_warmup_"
	w.Gauge(prefix+"enabled", "Whether Usenet warm on add is configured.", promSample(int64(boolToInt(status.Enabled))))
	w.Gauge(prefix+"ready", "Whether Usenet warm on add started.", promSample(int64(boolToInt(status.Ready))))
	w.Gauge(prefix+"queued", "New Usenet files waiting to warm.", promSample(status.Queued))
	w.Gauge(prefix+"inflight", "Whether the Usenet warmer is working on a file.", promSample(int64(boolToInt(status.Inflight))))
	w.Gauge(prefix+"paused", "Whether foreground activity is pausing the Usenet warmer.", promSample(int64(boolToInt(status.Paused))))
	w.Counter(prefix+"enqueued_total", "New Usenet files queued for warmup.", promtext.Sample{Value: float64(status.Enqueued)})
	w.Counter(prefix+"dropped_total", "Usenet warmups dropped from the bounded queue.", promtext.Sample{Value: float64(status.Dropped)})
	w.Counter(prefix+"completed_total", "Usenet files with both startup windows available after warmup.", promtext.Sample{Value: float64(status.Completed)})
	w.Counter(prefix+"skipped_total", "Usenet warmups skipped without a retry.", promtext.Sample{Value: float64(status.Skipped)})
	w.Counter(prefix+"failed_total", "Usenet warmups that failed.", promtext.Sample{Value: float64(status.Failed)})
	w.Counter(prefix+"pauses_total", "Usenet warmup pauses for foreground activity.", promtext.Sample{Value: float64(status.Pauses)})
	w.Counter(prefix+"fetch_starts_total", "Provider BODY fetches attempted by Usenet warmup.", promtext.Sample{Value: float64(status.FetchStarts)})
	w.Counter(prefix+"estimated_bytes_total", "Estimated provider payload bytes budgeted for Usenet warmup.", promtext.Sample{Value: float64(status.EstimatedBytes)})
	w.Counter(prefix+"canceled_total", "Usenet warmup attempts canceled by a pause or shutdown.", promtext.Sample{Value: float64(status.Canceled)})
	w.Counter(prefix+"fetched_bytes_total", "Decoded BODY payload bytes returned successfully to Usenet warmup.", promtext.Sample{Value: float64(status.FetchedBytes)})
}
