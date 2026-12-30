package daemon

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"flodni/internal/gostorm/native"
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
	if budgetBlocksFetch(h.path, start, limit-start, h.size) || rollingCovered(h.path, h.ram, start, limit) {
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

func (h *MkvHandle) recentPrediction(start int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for _, p := range h.predictions {
		if p.start == start && now.Before(p.until) {
			return true
		}
	}
	return false
}

func (h *MkvHandle) rememberPrediction(start int64) {
	h.mu.Lock()
	copy(h.predictions[1:], h.predictions[:])
	h.predictions[0] = prediction{start, time.Now().Add(2 * time.Second)}
	h.mu.Unlock()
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
	if h.recentPrediction(start) || !trySpeculativeSlot() {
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
	h.rememberPrediction(r.start)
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

const (
	nearGapChunks = 3
	maxGapChunks  = 9
	// Covers nine unaligned 16 MiB chunks even with 16 KiB pieces.
	maxGapPieces = 16384
	gapInterval  = 500 * time.Millisecond
)

var pumpGapFilePieces = native.FilePiecesBounded

// Only the pump loop owns this state. Keep distant attempts across reader
// advances, but give each near target its usual try per player chunk.
type pumpGap struct {
	next     time.Time
	base     int64
	tried    [maxGapChunks]bool
	followup *MkvHandle
}

func (g *pumpGap) move(base, chunk int64) {
	if g.base == base {
		return
	}
	n := 0
	if base > g.base {
		delta := min((base-g.base)/chunk, maxGapChunks)
		n = copy(g.tried[:], g.tried[delta:])
	}
	clear(g.tried[n:])
	clear(g.tried[:nearGapChunks])
	g.base = base
}

func repairMargin(share, chunk int64) int64 {
	lead := pumpLeadLimit(share, chunk)
	return min(lead, paceMargin(gc().FillPaceMarginMB<<20, lead, chunk))
}

// Bound aligned starts, including the last start exactly on the margin.
// Clamp before adding to stay within the file even at MaxInt64.
func repairLimits(base, player, chunk, stop, margin int64) (near, limit int64) {
	limit = base
	for i := 0; i < maxGapChunks && limit < stop && chunkWithinLead(limit, player, margin); i++ {
		limit += min(chunk, stop-limit)
		if i < nearGapChunks {
			near = limit
		}
	}
	return near, limit
}

func distantDeferral() *atomic.Int64 {
	if piecePressure.active.Load() {
		return &repairStats.pressure
	}
	for i := range fetchMetrics.inFlight {
		if fetchMetrics.inFlight[i].Load() > 0 {
			return &repairStats.demand
		}
	}
	if dataSlotWaits.Snapshot().Waiters > 0 {
		return &repairStats.slots
	}
	return nil
}

// Yield the loop in short steps instead of starting a potentially blocking
// forward read while a known follow-up is cooling down. No slot is held.
func (g *pumpGap) cooling(ctx context.Context, ps *NativePumpState, wait time.Duration) bool {
	h := g.followup
	if h == nil || h.released.Load() || !h.isPrimaryHandle.Load() || ps.resumeTarget.Load() != 0 ||
		ps.interruptPending.Load() || distantDeferral() != nil {
		return false
	}
	select {
	case <-ctx.Done():
	case <-time.After(min(wait, 100*time.Millisecond)):
	}
	return true
}

// A handle can remain in warmup without an SSD. Only a confirmation
// since this primary opened qualifies it for a speculative head repair.
// Check playback outside the handle lock, including after the fetch.
func (h *MkvHandle) confirmedHeadRepair(hash string) bool {
	if h.state.Load() != stateWarmup || !h.usesWarmup || warmup.DiskWarmup != nil || h.openedAt.IsZero() {
		return false
	}
	raw, _ := app.playbackRegistry.Load(h.path)
	ps, _ := raw.(*PlaybackState)
	if ps == nil {
		return false
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.Path == h.path && ps.Hash == hash && !ps.superseded() && ps.IsHealthy && !ps.IsStopped &&
		!ps.ConfirmedAt.IsZero() && !ps.ConfirmedAt.Before(h.openedAt)
}

func (g *pumpGap) repair(ctx context.Context, h *MkvHandle, ps *NativePumpState, cursor, chunk, player, share int64) bool {
	now := time.Now()
	if ps == nil || player <= resumeHeaderLimit || cursor <= player || player >= h.size ||
		chunk <= 0 || h.cold != nil || ctx.Err() != nil {
		return false
	}
	if now.Before(g.next) {
		return g.cooling(ctx, ps, g.next.Sub(now))
	}
	g.next, g.followup = now.Add(gapInterval), nil
	owner := activeStreamingPrimary(h.path, nil)
	if owner == nil || owner.cold != nil || owner.released.Load() ||
		owner.tailHold.Load() != 0 || owner.seqRun.Load() < primaryProofReads || !h.playbackIsLive() {
		return false
	}
	owner.mu.Lock()
	from := owner.requestEnd
	source := tailFillTarget{owner.hash, owner.fileID, owner.size}
	same := owner.pumpState == ps && owner.hash == h.hash && owner.fileID == h.fileID && owner.size == h.size &&
		atomic.LoadInt64(&owner.lastOff) == player
	owner.mu.Unlock()
	base := player / chunk * chunk
	near, limit := repairLimits(base, player, chunk, min(cursor, h.size), repairMargin(share, chunk))
	startup := owner.state.Load() != stateStreaming
	if startup {
		if !owner.confirmedHeadRepair(source.hash) {
			return false
		}
		// Exclude a chunk straddling the head boundary. Only EOF can
		// shorten the full chunk that reserveChunk would request.
		limit = near
		if warmup.FileSize < h.size {
			limit = min(limit, warmup.FileSize/chunk*chunk)
		}
	}
	if !same || from <= player || from >= limit || owner.cachedRun(from, limit) == limit-from {
		return false
	}
	// Only ordinary streaming falls back to the original near lookup.
	// An extra head check must never wait on engine locks.
	var pm *native.FilePieceMap
	if startup || limit > near {
		pm = pumpGapFilePieces(source.hash, source.fileID, from, limit, maxGapPieces)
	}
	if pm == nil {
		if startup || from >= near || limit > near && owner.cachedRun(from, near) == near-from {
			return false
		}
		limit = near
		pm = sessionFilePieces(source.hash, source.fileID, from, limit)
	}
	_, _, gap := computeAhead(from, limit, pm, owner.cachedRun)
	if gap == nil {
		return false
	}
	start := *gap / chunk * chunk
	end := start + min(h.size-start, chunk)
	if h.usesWarmup && warmup.DiskWarmup != nil && (start < warmup.FileSize || end > warmup.TailStart(h.size)) {
		return false
	}
	g.move(base, chunk)
	i := (start - base) / chunk
	if g.tried[i] {
		return false
	}
	if startup || i >= nearGapChunks {
		if reason := distantDeferral(); reason != nil {
			reason.Add(1)
			return false
		}
	}
	valid := func() bool {
		if pumpStateFor(h.path) != ps || ps.resumeTarget.Load() != 0 || ps.interruptPending.Load() ||
			activeStreamingPrimary(h.path, nil) != owner || !owner.playbackIsLive() ||
			startup && !owner.confirmedHeadRepair(source.hash) ||
			owner.tailHold.Load() != 0 || owner.refDropped.Load() || !owner.hasSlot.Load() || owner.seqRun.Load() < primaryProofReads {
			return false
		}
		owner.mu.Lock()
		off := atomic.LoadInt64(&owner.lastOff)
		current := owner.pumpState == ps && owner.hash == h.hash && owner.fileID == h.fileID &&
			owner.hash == source.hash && owner.fileID == source.fileID &&
			off >= player && off < owner.requestEnd && owner.requestEnd <= *gap
		owner.mu.Unlock()
		if !current || i < nearGapChunks {
			return current
		}
		// A second player may have joined during the fetch. Never walk
		// registries or cache shards while holding the primary's mutex.
		live := currentPumpBudget(h.path).share(gc().ReadAheadBudget, chunk)
		return chunkWithinLead(start, off, repairMargin(live, chunk))
	}
	if !valid() {
		return false
	}
	attempted, published := g.fetch(ctx, owner, ps, chunk, *gap, from, valid)
	if !attempted {
		return false
	}
	g.next = time.Now().Add(gapInterval)
	if published {
		pumpRepairPublications.Add(1)
		fillPace.NoteFill(false, end-start)
		g.afterPublication(owner, source, from, limit, *gap, chunk)
	} else {
		repairStats.unpublished.Add(1)
	}
	return true
}

func (g *pumpGap) fetch(ctx context.Context, owner *MkvHandle, ps *NativePumpState, chunk, gap, from int64, valid func() bool) (attempted, published bool) {
	start := gap / chunk * chunk
	r, ok := owner.reserveChunk(start, chunk, false)
	if !ok {
		return false, false
	}
	defer r.release()
	if !trySpeculativeSlot() {
		repairStats.slots.Add(1)
		return false, false
	}
	defer func() { <-masterDataSemaphore }()
	// Foreground work may have arrived while reserving the chunk.
	// Pressure after admission does not invalidate an in-flight fill.
	i := (start - g.base) / chunk
	if i >= nearGapChunks || owner.state.Load() == stateWarmup {
		if reason := distantDeferral(); reason != nil {
			reason.Add(1)
			return false, false
		}
	}
	// Allow a full 16 MiB chunk at 50 Mbit/s when there is runway.
	// An immediate miss is better left to demand after a short attempt.
	timeout := 4 * time.Second
	if gap-from < chunk/4 {
		timeout = time.Second
	}
	fetch, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	repair := &gapRead{owner: owner, gap: gap, cancel: cancel}
	if !ps.gapRead.CompareAndSwap(nil, repair) {
		return false, false
	}
	defer ps.gapRead.CompareAndSwap(repair, nil)
	g.tried[i] = true
	pumpRepairAttempts.Add(1)
	return true, r.fetch(fetch, valid)
}

// Compare from the same byte, even if the player advanced during I/O.
// A truncated or unavailable snapshot cannot prove a new frontier.
func (g *pumpGap) afterPublication(h *MkvHandle, source tailFillTarget, from, limit, before, chunk int64) {
	after := limit
	if h.cachedRun(from, limit) != limit-from {
		pm := pumpGapFilePieces(source.hash, source.fileID, from, limit, maxGapPieces)
		ahead, _, gap := computeAhead(from, limit, pm, h.cachedRun)
		after = from + ahead
		if gap == nil && after < limit {
			repairStats.unknown.Add(1)
			return
		}
	}
	// RAM coverage is keyed by path. A replacement during the observations
	// can make either a longer or shorter run belong to another file.
	if h.ram.Stale() {
		repairStats.unknown.Add(1)
		return
	}
	if after <= before {
		repairStats.noGain.Add(1)
		return
	}
	repairStats.advanced.Add(1)
	repairStats.prefixBytes.Add(after - before)
	if after < limit && !g.tried[(after-g.base)/chunk] {
		g.followup = h
	}
}
