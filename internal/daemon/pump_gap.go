package daemon

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"flodni/internal/readahead"
	"flodni/internal/warmup"
)

// A speculative read never leads a demand flight. A later demand can start
// immediately, and wins even if its progressive fill is still incomplete.
type speculativeChunk struct {
	h            *MkvHandle
	hash, key    string
	fileID       int
	start, limit int64
	fill         *readahead.Fill
	afterMiss    bool
}

// An ordinary reader without a pump retains the legacy streaming-miss
// prediction for an absent next key. Scans never gain cache-hit predictions,
// partial-chunk repairs or cold-file fetches through this exception.
func (h *MkvHandle) allowsSpeculation(start int64, afterMiss bool) bool {
	if !isScanRead(h) {
		return true
	}
	return afterMiss && h.cold == nil && h.size-start > 1 && !raCache.Exists(h.path, start)
}

func (h *MkvHandle) reserveChunk(start, chunk int64, afterMiss bool) (speculativeChunk, bool) {
	var r speculativeChunk
	if nativeBridge == nil || start < 0 || start >= h.size || (h.cold != nil && !h.cold.resolved.Load()) || h.released.Load() || !h.allowsSpeculation(start, afterMiss) {
		return r, false
	}
	limit := start + min(h.size-start, chunk)
	if budgetBlocksFetch(h.path, start, limit-start, h.size) {
		return r, false
	}
	h.mu.Lock()
	hash, fileID := h.hash, h.fileID
	h.mu.Unlock()
	if hash == "" || fileID <= 0 {
		return r, false
	}
	key := fmt.Sprintf("%s:%d", h.path, start)
	if _, busy := app.inFlightFetches.Load(h.demandKey(key)); busy {
		return r, false
	}
	if _, busy := app.inFlightPrefetches.LoadOrStore(key, true); busy {
		return r, false
	}
	fill, ok := raCache.PrepareSourceFill(h.path, start, limit, h.ram)
	if !ok {
		app.inFlightPrefetches.Delete(key)
		return r, false
	}
	return speculativeChunk{h, hash, key, fileID, start, limit, fill, afterMiss}, true
}

func (r speculativeChunk) release() {
	r.fill.Release()
	app.inFlightPrefetches.Delete(r.key)
}

func (r speculativeChunk) current() bool {
	h := r.h
	h.mu.Lock()
	same := h.hash == r.hash && h.fileID == r.fileID
	h.mu.Unlock()
	// Unlink can remove an open handle before the kernel calls Release.
	if _, registered := app.activeHandles.Load(h); h.openID != 0 && !registered {
		return false
	}
	if target, ok := tailFillTargets.Load(h.path); ok && target != (tailFillTarget{hash: r.hash, fileID: r.fileID, size: h.size}) {
		return false
	}
	_, demand := app.inFlightFetches.Load(h.demandKey(r.key))
	return same && !demand && !h.released.Load() && !h.wakeRefused.Load() &&
		h.allowsSpeculation(r.start, r.afterMiss) && !budgetBlocksFetch(h.path, r.start, r.limit-r.start, h.size)
}

func (r speculativeChunk) fetch(ctx context.Context, valid func() bool) bool {
	n := r.limit - r.start
	buf := borrowReadBuffer(loanPrefetch)
	defer returnReadBuffer(loanPrefetch, buf)
	if n > int64(len(*buf)) || ctx.Err() != nil || !r.current() || !valid() {
		return false
	}
	data := (*buf)[:n]
	got, err := nativeBridge.FetchBlockContext(ctx, r.hash, r.fileID, r.start, data)
	countEngineReadAhead(got)
	if err != nil || got <= 0 {
		return false
	}
	if got != len(data) || ctx.Err() != nil || !r.current() || !valid() || !r.fill.Publish(ctx, data) {
		fetchMetrics.discarded[loanPrefetch].Add(1)
		return false
	}
	noteFillAttributed(r.h.path, r.start, n, r.h.size)
	return true
}

type prediction struct {
	start int64
	until time.Time
}

// Playback predictions check the whole next chunk even when another,
// farther chunk has already landed.
func (h *MkvHandle) predictChunk(start, chunk int64, afterMiss bool) {
	if piecePressure.active.Load() {
		return
	}
	r, ok := h.reserveChunk(start, chunk, afterMiss)
	if !ok {
		return
	}
	h.mu.Lock()
	now := time.Now()
	recent := false
	for _, p := range h.predictions {
		if p.start == start && now.Before(p.until) {
			recent = true
			break
		}
	}
	h.mu.Unlock()
	if recent || !trySpeculativeSlot() {
		r.release()
		return
	}
	if afterMiss && !globalRateLimiter.TryAcquire() {
		<-masterDataSemaphore
		r.release()
		return
	}
	safeGo(func() { r.runPrediction(chunk) })
}

// Recheck after admission, before recording a cooldown or borrowing a
// buffer. A later pressure change does not discard an in-flight fill.
func (r speculativeChunk) runPrediction(chunk int64) {
	defer r.release()
	defer func() { <-masterDataSemaphore }()
	if piecePressure.active.Load() {
		return
	}
	h := r.h
	h.mu.Lock()
	copy(h.predictions[1:], h.predictions[:])
	h.predictions[0] = prediction{r.start, time.Now().Add(2 * time.Second)}
	h.mu.Unlock()
	r.fetch(context.Background(), func() bool {
		off := atomic.LoadInt64(&h.lastOff)
		return off >= r.start-chunk && off < r.limit && !h.shadowsActivePlayer()
	})
}

// Leave capacity for demand. Never queue while a reader needs the slot.
func trySpeculativeSlot() bool {
	select {
	case masterDataSemaphore <- struct{}{}:
		if len(masterDataSemaphore) < cap(masterDataSemaphore) {
			return true
		}
		<-masterDataSemaphore
	default:
	}
	return false
}

type gapRead struct {
	owner  *MkvHandle
	gap    int64
	cancel context.CancelFunc
}

// Only the primary owning the repair may interrupt it. Attached probes
// and late releases of an older pump generation leave it alone.
func (ps *NativePumpState) repairFor(owner *MkvHandle) *gapRead {
	if ps != nil {
		if r := ps.gapRead.Load(); r != nil && r.owner == owner {
			return r
		}
	}
	return nil
}

// Process totals at the repair admission and publication boundaries.
var pumpRepairAttempts, pumpRepairPublications atomic.Int64

// Only the pump loop owns this state. Check at most twice a second and
// attempt each target once per player chunk, even on timeout or eviction.
type pumpGap struct {
	next  time.Time
	base  int64
	tried [3]bool
}

func (g *pumpGap) repair(ctx context.Context, h *MkvHandle, ps *NativePumpState, cursor, chunk, player, share int64) bool {
	now := time.Now()
	if ps == nil || now.Before(g.next) || player <= resumeHeaderLimit || cursor <= player || player >= h.size ||
		chunk <= 0 || h.cold != nil || ctx.Err() != nil {
		return false
	}
	g.next = now.Add(500 * time.Millisecond)
	owner := activeStreamingPrimary(h.path, nil)
	if owner == nil || owner.cold != nil || owner.state.Load() != stateStreaming || owner.released.Load() ||
		owner.tailHold.Load() != 0 || owner.seqRun.Load() < primaryProofReads || !h.playbackIsLive() {
		return false
	}
	owner.mu.Lock()
	from := owner.requestEnd
	same := owner.pumpState == ps && owner.hash == h.hash && owner.fileID == h.fileID && owner.size == h.size &&
		atomic.LoadInt64(&owner.lastOff) == player
	owner.mu.Unlock()
	base := player / chunk * chunk
	limit := min(cursor, h.size)
	if (limit-base)/chunk >= int64(len(g.tried)) {
		limit = base + int64(len(g.tried))*chunk
	}
	if !same || from <= player || from >= limit || raCache.CoveredRun(h.path, from, limit) == limit-from {
		return false
	}
	pm := sessionFilePieces(h.hash, h.fileID, from, limit)
	_, _, gap := computeAhead(from, limit, pm, func(off, end int64) int64 { return raCache.CoveredRun(h.path, off, end) })
	if gap == nil {
		return false
	}
	start := *gap / chunk * chunk
	end := start + min(h.size-start, chunk)
	if h.usesWarmup && warmup.DiskWarmup != nil && (start < warmup.FileSize || end > warmup.TailStart(h.size)) {
		return false
	}
	if g.base != base {
		g.base, g.tried = base, [3]bool{}
	}
	i := (start - base) / chunk
	if g.tried[i] {
		return false
	}

	// Use the same share as the forward reader, including its reservation
	// for other players' unread tails. Repairs never draw bulk tokens.
	lead := pumpLeadLimit(share, chunk)
	if !chunkWithinLead(start, player, min(lead, paceMargin(gc().FillPaceMarginMB<<20, lead, chunk))) {
		return false
	}
	valid := func() bool {
		if pumpStateFor(h.path) != ps || ps.resumeTarget.Load() != 0 || ps.interruptPending.Load() ||
			activeStreamingPrimary(h.path, nil) != owner || !owner.playbackIsLive() ||
			owner.tailHold.Load() != 0 || owner.refDropped.Load() || !owner.hasSlot.Load() || owner.seqRun.Load() < primaryProofReads {
			return false
		}
		owner.mu.Lock()
		defer owner.mu.Unlock()
		off := atomic.LoadInt64(&owner.lastOff)
		return owner.pumpState == ps && owner.hash == h.hash && owner.fileID == h.fileID &&
			off >= player && off < owner.requestEnd && owner.requestEnd <= *gap
	}
	if !valid() {
		return false
	}
	r, ok := owner.reserveChunk(start, chunk, false)
	if !ok {
		return false
	}
	defer r.release()
	if !trySpeculativeSlot() {
		return false
	}
	defer func() { <-masterDataSemaphore }()
	// Allow a full 16 MiB chunk at 50 Mbit/s when there is runway.
	// An immediate miss is better left to demand after a short attempt.
	timeout := 4 * time.Second
	if *gap-from < chunk/4 {
		timeout = time.Second
	}
	fetch, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	repair := &gapRead{owner: owner, gap: *gap, cancel: cancel}
	if !ps.gapRead.CompareAndSwap(nil, repair) {
		return false
	}
	defer ps.gapRead.CompareAndSwap(repair, nil)
	g.tried[i] = true
	pumpRepairAttempts.Add(1)
	if r.fetch(fetch, valid) {
		pumpRepairPublications.Add(1)
		fillPace.NoteFill(false, end-start)
	}
	g.next = time.Now().Add(500 * time.Millisecond)
	return true
}
