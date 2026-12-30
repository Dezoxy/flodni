package daemon

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	"flodni/internal/promtext"
)

// The read path starts a pump again when a read misses the cache, and the end of the file or
// an idle timeout drop a pump out from under a player that is served from the cache or from
// demand fetches. The watchdog is the backstop for any such gap: a confirmed playback with a
// live handle and no pump is given its pump back.
//
// pumpWatchdogInterval is the check period: no existing tick fits (the cleanup sweep runs
// every five minutes, the others belong to other subsystems), and a pass is a walk over the
// playback registry and the open handles, off the read path. pumpWatchdogGrace is two periods:
// the normal gaps (a handle handoff, a release followed by a reopen) close well inside it,
// so a pump is missing for longer than that only when nothing is going to start one.
const (
	pumpWatchdogInterval = 5 * time.Second
	pumpWatchdogGrace    = 10 * time.Second
)

// pumpWatchdogRestarts counts the pumps the watchdog started.
var pumpWatchdogRestarts atomic.Int64

// A prospective lead can reach EOF before a late-confirmed player ever
// gets a pump. Bind this exception to one primary and one playback.
type firstPump struct {
	h         *MkvHandle
	ps        *PlaybackState
	session   time.Time
	stopEpoch uint64
}

// Called with h.mu held. Both creation and attachment set pumpState.
// Dropping an orphaned attachment clears it and sets refDropped together.
// A refused slot leaves both untouched, so the watchdog can retry.
func (h *MkvHandle) firstPumpReaderLocked() bool {
	_, open := app.activeHandles.Load(h)
	return open && !h.released.Load() && !h.forceClosed && !h.wakeRefused.Load() &&
		h.pumpState == nil && !h.refDropped.Load() && h.hash != "" && h.fileID > 0 &&
		(h.cold == nil || h.cold.resolved.Load()) && h.isPrimaryHandle.Load() &&
		h.tailHold.Load() == 0 && h.seqRun.Load() >= secondaryProof &&
		h.sequentialBytes.Load() >= secondaryBytes &&
		time.Since(time.Unix(0, h.lastRead.Load())) <= primaryActiveWindow()
}

// Caller holds ps.mu for reading. A restored confirmation alone cannot
// turn a later scan of the same path into a first fill.
func (f firstPump) confirmedLocked(hash string) bool {
	ps := f.ps
	return ps.Path == f.h.path && ps.Hash == hash && !ps.superseded() &&
		ps.IsHealthy && !ps.IsStopped && ps.SessionStart.Equal(f.session) && ps.stopEpoch == f.stopEpoch &&
		!f.h.openedAt.IsZero() && !ps.ConfirmedAt.Before(f.h.openedAt)
}

func (h *MkvHandle) needsFirstPump(ps *PlaybackState, share, chunk int64) (firstPump, bool) {
	if chunk <= 0 || !h.mu.TryLock() {
		return firstPump{}, false
	}
	eligible, hash := h.firstPumpReaderLocked(), h.hash
	h.mu.Unlock()
	if !eligible || h.ram.Stale() || h.cold != nil && !torrentLive(hash) {
		return firstPump{}, false
	}
	ps.mu.RLock()
	f := firstPump{h, ps, ps.SessionStart, ps.stopEpoch}
	confirmed := f.confirmedLocked(hash)
	ps.mu.RUnlock()
	// Inspect only the near playback window in RAM and rolling storage.
	// Leave a short remainder to demand and prediction.
	off := h.playbackPosition()
	if !confirmed || off <= resumeHeaderLimit || h.size-off < minLeadShare {
		return firstPump{}, false
	}
	limit := off + min(h.size-off, repairMargin(share, chunk))
	gap := off + h.cachedRun(off, limit)
	return f, gap < limit && h.size-gap >= minLeadShare
}

// A scrape needs only the live handles. The watchdog also keeps the
// identity of any first fill until the next check.
func playingWithoutPump() map[string]*MkvHandle { return pumpCandidates(nil) }

func pumpCandidates(first map[string]firstPump) map[string]*MkvHandle {
	out := map[string]*MkvHandle{}
	app.playbackRegistry.Range(func(k, v interface{}) bool {
		path, _ := k.(string)
		ps, ok := v.(*PlaybackState)
		if !ok || !ps.GetStatus() {
			return true
		}
		if _, live := app.activePumps.Load(path); live {
			return true
		}
		var best *MkvHandle // the primary: a probe is never made the player's handle
		app.activeHandles.Range(func(key, _ interface{}) bool {
			h, ok := key.(*MkvHandle)
			if !ok || h.path != path || h.released.Load() || !h.isPrimaryHandle.Load() {
				return true
			}
			if best == nil || h.lastRead.Load() > best.lastRead.Load() {
				best = h
			}
			return true
		})
		if best == nil {
			return true
		}
		// Estimate the lead with one more pump and only other paths' tails.
		budget, chunk := gc().ReadAheadBudget, raCache.ChunkSize(path)
		share := currentPumpBudget(path).share(budget, chunk)
		lead := pumpLeadLimit(share, chunk)
		off := best.followOff()
		if pumpAtEnd(off, best.size, lead, chunk) {
			if f, needed := best.needsFirstPump(ps, share, chunk); needed {
				out[path] = best
				if first != nil {
					first[path] = f
				}
			}
			return true
		}
		// Another player can shrink the lead after this pump reached EOF.
		// A fully resident tail needs no restart. Check at most one cache
		// budget, without refreshing the chunks' access times.
		if off >= 0 && best.size-off <= budget && raCache.CoveredRun(path, off, best.size) == best.size-off {
			return true
		}
		out[path] = best
		return true
	})
	return out
}

// pumpWatchdog remembers since when each playing file has had no pump.
type pumpWatchdog struct {
	since map[string]time.Time
	first map[string]firstPump
}

func newPumpWatchdog() *pumpWatchdog { return &pumpWatchdog{since: map[string]time.Time{}} }

// tick is one pass at time now: files that have a pump again are forgotten, and a file with
// none for pumpWatchdogGrace gets one through the normal attach and slot path.
func (w *pumpWatchdog) tick(now time.Time) {
	first := make(map[string]firstPump)
	missing := pumpCandidates(first)
	previous := w.first
	w.first = first
	for path := range w.since {
		if _, still := missing[path]; !still {
			delete(w.since, path)
		}
	}
	for path, h := range missing {
		since, seen := w.since[path]
		f, initial := first[path]
		if !seen || f != previous[path] {
			w.since[path] = now
			continue
		}
		if now.Sub(since) < pumpWatchdogGrace {
			continue
		}
		w.since[path] = now // a refused slot is tried again after another grace period
		logger.Warn(fmt.Sprintf("[Pump] watchdog: no pump for %s during playback for %ds; restarting", filepath.Base(path), int(now.Sub(since).Seconds())), "file", filepath.Base(path))
		h.mu.Lock()
		hash, fileID := h.hash, h.fileID
		h.mu.Unlock()
		if hash == "" || h.released.Load() {
			continue
		}
		var guard *firstPump
		if initial {
			guard = &f
		} else {
			h.dropOrphanedPumpRef()
		}
		if h.startPumpFor(hash, fileID, true, guard) {
			pumpWatchdogRestarts.Add(1)
		}
	}
}

// startPumpWatchdog runs the watchdog every pumpWatchdogInterval until stop closes.
func startPumpWatchdog(stop <-chan struct{}) {
	w := newPumpWatchdog()
	safeGo(func() {
		t := time.NewTicker(pumpWatchdogInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				w.tick(time.Now())
			case <-stop:
				return
			}
		}
	})
}

func collectPumpWatchdogProm(w *promtext.Writer) {
	w.Gauge("flodni_playing_sessions_without_pump",
		"Confirmed playbacks with an open primary handle and no read-ahead pump right now, excluding fully cached RAM tails. Within the last lead only active readers awaiting a first fill count. The watchdog tries after 10 s.",
		promSample(int64(len(playingWithoutPump()))))
	w.Counter("flodni_pump_watchdog_restarts_total",
		"Pumps the watchdog started for a confirmed playback that had none for 10 s.",
		promSample(pumpWatchdogRestarts.Load()))
}
