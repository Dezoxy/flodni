package daemon

import (
	"sync/atomic"
	"time"
)

const (
	subtitlePassPlaybackLead = 4 << 20
	subtitlePassSlowRead     = 250 * time.Millisecond
)

// subtitlePassSteadyPlayback admits only confirmed, buffered primary readers
// on every active pump. An unconfirmed, missing or interrupted primary keeps
// the existing foreground exclusion.
func subtitlePassSteadyPlayback() bool {
	if app == nil || raCache == nil || oldestFuseRead(time.Now()) >= subtitlePassSlowRead {
		return false
	}
	pumps, stable := 0, true
	app.activePumps.Range(func(path, value any) bool {
		pumps++
		pump := value.(*NativePumpState)
		stable = !pump.interruptPending.Load() && anyLiveHandleMatching(path.(string), func(h *MkvHandle) bool {
			return h.subtitlePassBuffered(h.followOff(), 0)
		})
		return stable
	})
	if !stable || pumps == 0 {
		return false
	}
	// A confirmed or inferred open without a working pump is still
	// foreground, even if a different viewer has a buffered pump.
	app.playbackRegistry.Range(func(path, value any) bool {
		ps := value.(*PlaybackState)
		if !ps.GetStatus() && !ps.IsInferredPlayback() {
			return true
		}
		if _, ok := app.activePumps.Load(path); !ok && anyLiveHandleFor(path.(string)) {
			stable = false
		}
		return stable
	})
	return stable
}

func (h *MkvHandle) subtitlePassBuffered(off int64, n int) bool {
	if off < 0 || off >= h.size || h.released.Load() || !h.isPrimaryHandle.Load() ||
		h.seqRun.Load() < primaryProofReads || h.tailHold.Load() != 0 {
		return false
	}
	value, ok := app.playbackRegistry.Load(h.path)
	if !ok || !value.(*PlaybackState).GetStatus() {
		return false
	}
	value, ok = app.activePumps.Load(h.path)
	if !ok || value.(*NativePumpState).interruptPending.Load() {
		return false
	}
	if n > 0 && !advanceProvesStreaming(atomic.LoadInt64(&h.lastOff), off, int64(n), h.size,
		gc().SequentialTolerance, gc().StreamingThreshold) {
		return false
	}
	lead := int64(n) + subtitlePassPlaybackLead
	return lead <= h.size-off && raCache.CoveredRun(h.path, off, off+lead) == lead
}

func subtitlePassSourceInUse(hash string) bool {
	if app == nil || hash == "" {
		return false
	}
	if anyLiveHandleForHashExcept(hash, "") {
		return true
	}
	// Confirmed pumps may temporarily outlive all handles. The playback
	// registry still binds the pump path to its resolved source.
	inUse := false
	app.activePumps.Range(func(path, _ any) bool {
		if value, ok := app.playbackRegistry.Load(path); ok {
			ps := value.(*PlaybackState)
			ps.mu.RLock()
			inUse = ps.Hash == hash
			ps.mu.RUnlock()
		}
		return !inUse
	})
	return inUse
}

// subtitlePassViewerOwnsSource discounts a maintenance-started generation
// only while a confirmed primary still uses its pump.
func subtitlePassViewerOwnsSource(hash string) bool {
	inUse := false
	app.activePumps.Range(func(path, _ any) bool {
		if value, ok := app.playbackRegistry.Load(path); ok {
			ps := value.(*PlaybackState)
			ps.mu.RLock()
			confirmed := ps.IsHealthy && !ps.IsStopped && ps.Hash == hash
			ps.mu.RUnlock()
			inUse = confirmed && anyLiveHandleMatching(path.(string), func(h *MkvHandle) bool {
				if h.released.Load() || !h.isPrimaryHandle.Load() {
					return false
				}
				h.mu.Lock()
				defer h.mu.Unlock()
				return h.hash == hash
			})
		}
		return !inUse
	})
	return inUse
}
