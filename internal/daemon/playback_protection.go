package daemon

import (
	"context"
	"slices"
	"time"
)

const (
	secondaryProof = primaryProofReads * 4
	secondaryBytes = 16 << 20
)

// Protect the unread suffix after a successful FUSE reply. While the
// request is in flight or a probe holds playback elsewhere, use the
// pump's follow position. An older reply updates only its own request.
func (h *MkvHandle) playbackPosition() int64 {
	r := h.latestRead.Load()
	off := h.followOff()
	if r != nil && off >= r.off && off < r.end {
		if end := r.deliveredEnd.Load(); end > off {
			return end
		}
	}
	return off
}

// A second FUSE open may be a short analysis pass. Require the long
// sequential proof even with two confirmed players. Without two distinct
// player IDs require more sustained progress than a typical index probe.
func (h *MkvHandle) secondaryPosition(primary int64, paired bool) bool {
	return !h.isPrimaryHandle.Load() && h.seqRun.Load() >= secondaryProof &&
		(paired || h.sequentialBytes.Load() >= secondaryBytes) &&
		h.tailHold.Load() == 0 && abs(h.playbackPosition()-primary) >= max(1, gc().ReadAheadBase) &&
		time.Since(time.Unix(0, h.lastRead.Load())) <= primaryActiveWindow()
}

// Playback offsets are independent of pump ownership. Only read atomic or
// immutable handle fields here: the cache may be evicting during a write.
// Read playback state without holding a shard lock, then check sources.
func playbackOffsets(path string) []int64 {
	offsets, _ := playbackReaders(path)
	return offsets
}

// Keep the newest qualifying Open alongside the offsets. A later stop
// can distinguish a new sustained reader from progress on the same pair.
func playbackReaders(path string) ([]int64, time.Time) {
	v, _ := app.playbackRegistry.Load(path)
	ps, _ := v.(*PlaybackState)
	if ps == nil || ps.removed.Load() {
		return nil, time.Time{}
	}
	confirmed := ps.GetStatus()
	if !confirmed && !ps.IsInferredPlayback() {
		return nil, time.Time{}
	}
	paired := ps.multipleViewers()
	primary := int64(-1)
	var newest time.Time
	activePrimary := false
	var others []*MkvHandle
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.path != path || h.released.Load() || h.wakeRefused.Load() || h.ram.Stale() ||
			h.cold != nil && (!h.cold.resolved.Load() || !confirmed && !h.cold.proved.Load()) {
			return true
		}
		off := h.playbackPosition()
		if off >= 0 && off <= h.size && h.size > 0 {
			if h.isPrimaryHandle.Load() {
				if off > primary {
					primary = off
					newest = h.openedAt
					activePrimary = h.streamedOnce.Load() && time.Since(time.Unix(0, h.lastRead.Load())) <= primaryActiveWindow()
				}
			} else if h.seqRun.Load() >= secondaryProof {
				others = append(others, h)
			}
		}
		return true
	})
	if primary < 0 {
		return nil, time.Time{}
	}
	offsets := []int64{primary}
	// A paused primary keeps its cache but cannot count as a second
	// sustained reader or defeat the last anonymous stop.
	if !activePrimary {
		return offsets, time.Time{}
	}
	for _, h := range others {
		if h.secondaryPosition(primary, paired) {
			offsets = append(offsets, h.playbackPosition())
			if h.openedAt.After(newest) {
				newest = h.openedAt
			}
		}
	}
	slices.Sort(offsets)
	return slices.Compact(offsets), newest
}

func (h *MkvHandle) secondaryPlayback() bool {
	if h.isPrimaryHandle.Load() || h.seqRun.Load() < secondaryProof || h.released.Load() {
		return false
	}
	off := h.playbackPosition()
	positions := playbackOffsets(h.path)
	return len(positions) > 1 && slices.Contains(positions, off)
}

// Advance at most one chunk per completed read, one outstanding fill per
// secondary. Reuse speculative reservations, generation checks, demand
// priority and slot limits. Never seek the shared native reader.
func (h *MkvHandle) fillSecondary() {
	if h.secondary.Load() != nil || !h.secondaryPlayback() || distantDeferral() != nil {
		return
	}
	chunk := raCache.ChunkSize(h.path)
	off := h.playbackPosition()
	share := currentPumpBudget(h.path).share(gc().ReadAheadBudget, chunk)
	limit := off + min(h.size-off, repairMargin(share, chunk))
	gap := off + h.cachedRun(off, limit)
	if gap >= limit {
		return
	}
	start := gap / chunk * chunk
	r, ok := h.reserveChunk(start, chunk, false)
	if !ok {
		return
	}
	if h.recentPrediction(start) || !trySpeculativeSlot() {
		r.release()
		return
	}
	if !globalRateLimiter.TryAcquire() {
		<-masterDataSemaphore
		r.release()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	read := &gapRead{owner: h, gap: gap, cancel: cancel}
	if !h.secondary.CompareAndSwap(nil, read) {
		cancel()
		<-masterDataSemaphore
		r.release()
		return
	}
	safeGo(func() {
		defer r.release()
		defer func() { <-masterDataSemaphore }()
		defer h.secondary.CompareAndSwap(read, nil)
		defer cancel()
		// Hold off retries even after a slow failure or immediate eviction.
		// Publication can succeed without leaving the gap resident.
		defer h.rememberPrediction(start)
		if r.fetch(ctx, func() bool {
			pos := h.playbackPosition()
			return pos >= off && pos < r.limit && h.secondaryPlayback() && !piecePressure.active.Load()
		}) && !h.ram.Stale() && raCache.CoveredRun(h.path, gap, r.limit) == r.limit-gap {
			multiViewerFills.Add(1)
		}
	})
}
