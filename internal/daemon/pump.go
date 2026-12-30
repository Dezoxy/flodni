package daemon

import (
	"context"
	"flodni/internal/gostorm/torr"
	torrstor "flodni/internal/gostorm/torr/storage/torrstor"
	"flodni/internal/readahead"
	"flodni/internal/warmup"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"
)

// tailFillTarget carries what EnsureTail needs, resolved at Open and read on media.stop.
type tailFillTarget struct {
	hash   string
	fileID int
	size   int64
}

// A real saved position is past resumeHeaderLimit, so its negation
// cannot collide with this request to follow the first playback read.
const unknownResumeTarget int64 = -1

// NativePumpState tracks a shared pump across multiple handles for the same file.
type NativePumpState struct {
	ram              *readahead.Source // independent of the lifetime of the creating handle
	cancel           context.CancelFunc
	reader           streamReader
	path             string
	refCount         int32
	playerOff        int64                   // last known player position, saved on handle release
	seekShare        atomic.Int64            // sampled by the pump, no registry walk on a foreground read
	pumpOff          atomic.Int64            // where the pump fetches next; read by /api/sessions
	gapRead          atomic.Pointer[gapRead] // repair owned by this pump generation
	interruptPending atomic.Bool             // prevents cascade: only the first handle per seek fires Interrupt()
	resumeTarget     atomic.Int64            // negative saved offset (-1 unknown), positive correction, zero inactive

	// Fill pacing (pump_pace.go). startedAt is the pump's start on the pacer's clock, in
	// Unix nanoseconds (0 = not set); startOff is where it started, the anchor of its lead
	// while no primary handle reports the player's position.
	startedAt  atomic.Int64
	startOff   atomic.Int64
	fullSeen   atomic.Bool  // the time-to-full-lead sample has been taken
	pacedUntil atomic.Int64 // the pacer parked this pump until about this time (pacer clock, ns)
}

// Called under pumpCreationMu. A retired reader cannot serve the new
// file. Remove only that exact entry and let the caller start its own.
func pumpForAttach(path string) *NativePumpState {
	ps := pumpStateFor(path)
	if ps != nil && ps.ram.Stale() {
		if app.activePumps.CompareAndDelete(path, ps) && ps.cancel != nil {
			ps.cancel()
		}
		return nil
	}
	return ps
}

// attachToExistingPump links the handle to a running pump exactly once. The caller holds
// pumpCreationMu, which serializes attaches on this path, and the hasSlot re-check under
// h.mu keeps the state assignment and the refCount increment together: two reads racing on
// the same handle would otherwise both attach, and Release could never bring refCount back
// to zero, pinning the pump and its slot until the reader idle timeout.
func (h *MkvHandle) attachToExistingPump(ps *NativePumpState) bool {
	_, ok := h.attachRef(ps)
	return ok
}

// attachRef is attachToExistingPump returning the pump's reference count after the attach. A
// handle that has taken its slot already, or was released, attaches to nothing.
func (h *MkvHandle) attachRef(ps *NativePumpState) (int32, bool) {
	h.mu.Lock()
	// A pending open can still resolve to a different file. Its hash
	// must be fixed before taking a reader reference and an open count.
	if h.hasSlot.Load() || h.released.Load() || h.forceClosed ||
		(h.ram != nil && h.hash == "") || h.ram.Stale() || ps.ram.Stale() {
		h.mu.Unlock()
		return 0, false
	}
	h.hasSlot.Store(true)
	h.refDropped.Store(false)
	h.pumpState = ps
	h.isWatching = true
	h.nativeReader = ps.reader
	h.pumpCancel = ps.cancel
	h.mu.Unlock()
	newRefs := atomic.AddInt32(&ps.refCount, 1)
	h.countOpen()
	if h.released.Load() { // a Release ran before the count was taken: nothing else gives it back
		h.uncountOpen()
	}
	return newRefs, true
}

// countOpen and uncountOpen pair the open tracker's count with this handle: one Inc while
// the handle holds a pump reference, whatever the number of pumps it went through, and one
// Dec when it gives the reference up (Release, the sweep, a pump that is gone). A late
// count after a release or sweep cannot restore an already dropped reference.
func (h *MkvHandle) countOpen() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.openCounted && !h.released.Load() && !h.refDropped.Load() {
		globalOpenTracker.Inc(h.hash, h.path)
		h.openCounted = true
	}
}

func (h *MkvHandle) uncountOpen() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.openCounted {
		globalOpenTracker.Dec(h.hash, h.path)
		h.openCounted = false
	}
}

// Cancel only the pump observed by cleanup. A replacement can start
// while the registry entry is expiring or the old pump is winding down.
func terminateOrphanPump(path string, pump *NativePumpState) bool {
	if pump == nil {
		return false
	}
	// A new reader can also reuse the orphan during the SQLite wait.
	// Serialize this last check with attach, then cancel outside the lock.
	pumpCreationMu.Lock()
	removed := !anyLiveHandleFor(path) && app.activePumps.CompareAndDelete(path, pump)
	pumpCreationMu.Unlock()
	if !removed {
		return false
	}
	if pump.cancel != nil {
		pump.cancel()
	}
	return true
}

// startNativePump acquires a slot and starts the background pump.
// Called from Open (proactive) or Read (rescue for late resolution).
// scanSlotLimit is how many pump slots a not-yet-confirmed playback may find taken before it
// is denied one. capacity is the semaphore's, fixed at make(): reading the live config here
// would apply half of a limit change, since the channel itself cannot be resized.
// The floor of 1 matters because a request cannot reach IsHealthy without pumping first.
func scanSlotLimit(capacity int, anyHealthyPlayback bool) int {
	if anyHealthyPlayback {
		return 5
	}
	if n := capacity - 5; n > 1 {
		return n
	}
	return 1
}

// Open, a late resolution and a recovered play compete for the first
// startup. Keep I/O outside Once so a losing webhook never waits on the
// ordinary starter's SQLite resume lookup.
func (h *MkvHandle) claimPumpStart() bool {
	owner := false
	h.pumpOnce.Do(func() { owner = true })
	return owner
}

func (h *MkvHandle) startNativePump(finalHash string, fileIdx int) {
	h.startPumpWithResume(finalHash, fileIdx, true)
}

// A recovered early play cannot wait on SQLite while Open and Release
// rendezvous. Normal pump starts keep the persisted resume fallback.
func (h *MkvHandle) startPumpWithResume(finalHash string, fileIdx int, useDB bool) {
	h.startPumpFor(finalHash, fileIdx, useDB, nil)
}

// Report only our own successful publication. An attachment has no new
// pump, and a short fill may already have left the registry on return.
func (h *MkvHandle) startPumpFor(finalHash string, fileIdx int, useDB bool, first *firstPump) bool {
	// 1. Verify we don't already have a slot or an active pump
	if h.hasSlot.Load() {
		return false
	}

	isHealthy := false
	if val, ok := app.playbackRegistry.Load(h.path); ok {
		if ps, ok := val.(*PlaybackState); ok && ps.GetStatus() {
			isHealthy = true
		}
	}

	// StrategicReserve: limit background scan slots.
	// If any confirmed playback is active (IsHealthy), tighten the limit to 5 slots
	// so the scan cannot consume memory that the active stream needs.
	// Without active playback, allow up to MasterConcurrencyLimit-5 (default 20).
	canTakeSlot := true
	if !isHealthy {
		anyHealthyPlayback := false
		app.playbackRegistry.Range(func(_, v interface{}) bool {
			if ps, ok := v.(*PlaybackState); ok && ps.GetStatus() {
				anyHealthyPlayback = true
				return false
			}
			return true
		})
		scanLimit := scanSlotLimit(cap(masterDataSemaphore), anyHealthyPlayback)
		if len(masterDataSemaphore) >= scanLimit {
			canTakeSlot = false
			logger.Info(fmt.Sprintf("[StrategicReserve] Denying pump slot to background scan (Saturation: %d/%d, healthyPlayback=%v): %s", len(masterDataSemaphore), gc().MasterConcurrencyLimit, anyHealthyPlayback, filepath.Base(h.path)), "any_healthy_playback", anyHealthyPlayback, "file", filepath.Base(h.path))
		}
	}

	if !canTakeSlot {
		return false
	}

	pumpCreationMu.Lock()

	if ps := pumpForAttach(h.path); ps != nil {
		if first != nil { // another starter already closed the observed gap
			pumpCreationMu.Unlock()
			return false
		}
		if newRefs, attached := h.attachRef(ps); attached {
			// Primary reconnect (refCount 0→1): inherit player position.
			// Secondary handles (Plex probes at arbitrary offsets): no inheritance.
			if newRefs == 1 && !h.shadowsActivePlayer() {
				becomePrimary(h, promoteAttachFirstRef, atomic.LoadInt64(&ps.playerOff), h.seqAdvances.Load())
				if curPos := atomic.LoadInt64(&ps.playerOff); curPos > 0 {
					atomic.StoreInt64(&h.lastOff, curPos)
				}
			}
			logger.Info(fmt.Sprintf("[V264] Attached to existing pump (Refs: %d, primary=%v): %s", newRefs, h.isPrimaryHandle.Load(), filepath.Base(h.path)), "new_refs", newRefs, "file", filepath.Base(h.path))
		}
		pumpCreationMu.Unlock()
		return false
	}

	// Release mutex before blocking on semaphore to avoid holding it during I/O.
	pumpCreationMu.Unlock()

	select {
	case masterDataSemaphore <- struct{}{}:
		// Double-check activePumps after acquiring semaphore (another goroutine may have created it).
		pumpCreationMu.Lock()
		if ps := pumpForAttach(h.path); ps != nil {
			<-masterDataSemaphore
			if first != nil {
				pumpCreationMu.Unlock()
				return false
			}
			if newRefs, attached := h.attachRef(ps); attached && newRefs == 1 && !h.shadowsActivePlayer() {
				becomePrimary(h, promoteAttachFirstRefLate, atomic.LoadInt64(&ps.playerOff), h.seqAdvances.Load())
				if curPos := atomic.LoadInt64(&ps.playerOff); curPos > 0 {
					atomic.StoreInt64(&h.lastOff, curPos)
				}
			}
			pumpCreationMu.Unlock()
			return false
		}
		if h.released.Load() { // a Release came in: a pump on this handle would have no one to end it
			<-masterDataSemaphore
			pumpCreationMu.Unlock()
			return false
		}

		// The pump's creator is its primary, unless a player is watching through another handle
		// (a probe that opens while no pump is registered must not take the primary this way).
		if first == nil && !h.shadowsActivePlayer() {
			becomePrimary(h, promotePumpCreator, h.followOff(), h.seqAdvances.Load())
		}
		// Capture the reader now and pass it to the pump goroutine: re-reading h.nativeReader
		// inside the goroutine raced with Release setting it to nil, and the resulting early
		// return (before the teardown defer) leaked the master slot.
		pumpReader := nativeBridge.NewStreamReader(finalHash, fileIdx, h.size)
		var pieceLen int64
		if tr := torr.PeekTorrent(finalHash); tr != nil && tr.Torrent != nil {
			if info := tr.Torrent.Info(); info != nil && info.PieceLength > 0 {
				pieceLen = int64(info.PieceLength)
				pumpReader.SetPieceLen(pieceLen)
			}
		}

		// Register in activePumps BEFORE releasing lock, but BEFORE doing I/O
		pumpCtx, pumpCancel := context.WithCancel(context.Background())
		sharedState := &NativePumpState{
			cancel:   pumpCancel,
			reader:   pumpReader,
			path:     h.path,
			refCount: 1,
		}
		if first != nil && h.cold != nil && !torrentLive(finalHash) ||
			!h.publishPumpFor(sharedState, !useDB, pieceLen, first) {
			pumpCreationMu.Unlock()
			sharedState.discardUnpublished()
			return false
		}
		h.countOpen()
		if h.released.Load() { // as in attachRef; and no pump is left for a handle that is gone
			h.uncountOpen()
			pumpCancel()
		}
		pumpCreationMu.Unlock() // SUCCESS: Shared state registered, global lock released

		logger.Info(fmt.Sprintf("[V264] Native Pump Started (Slot Acquired): %s", filepath.Base(h.path)), "file", filepath.Base(h.path))

		// Seed h.lastOff from the persisted resume position (V750 playback_states.last_seek_off)
		// before any of the anchoring logic below runs, so a cold pump-start (h.lastOff still -1,
		// no live signal yet) for a file resumed deep into its runtime is treated exactly like an
		// inherited primary-reconnect position (see newRefs==1 above) instead of starting near
		// MaxCachedOffset/0 - without this, resuming at e.g. 19GB left the pump buffering from
		// scratch while the player was served entirely by FetchBlock until something else caught
		// up. >2MB matches the existing real-playback-vs-scanner threshold (main.go IsInferredPlayback).
		if atomic.LoadInt64(&h.lastOff) < 0 {
			val, _ := app.playbackRegistry.Load(h.path)
			ps, _ := val.(*PlaybackState)
			h.seedPumpResume(finalHash, ps, useDB)
		}

		// First fills start at the player. A partial chunk beyond a
		// gap can otherwise hide it all the way to EOF on a cold file.
		// The pump skips complete chunks as usual.
		var resumeOffset int64
		if first != nil {
			resumeOffset = h.playbackPosition()
		} else {
			resumeOffset = raCache.MaxCachedOffset(h.path)
		}

		// Start pump near end of warmup zone so it buffers past 64MB before SSD handover.
		if first == nil && h.usesWarmup && warmup.DiskWarmup != nil && h.hash != "" {
			diskOffset := warmup.DiskWarmup.GetAvailableRange(h.hash, h.fileID)
			if diskOffset > 16*1024*1024 {
				safetyMargin := int64(16 * 1024 * 1024)
				skipOffset := diskOffset - safetyMargin
				if skipOffset > resumeOffset {
					resumeOffset = skipOffset
					logger.Info(fmt.Sprintf("[DiskWarmup] PUMP SKIP: Starting from %.1fMB to bridge SSD handover", float64(resumeOffset)/(1<<20)))
				}
			}
		}

		// Anchor pump to player position when MaxCachedOffset is stale-high to prevent EOF loops.
		if playerOff := atomic.LoadInt64(&h.lastOff); playerOff > 0 {
			chunkSize := raCache.ChunkSize(h.path)
			if resumeOffset > playerOff+chunkSize*2 {
				aligned := (playerOff / chunkSize) * chunkSize
				logger.Info(fmt.Sprintf("[V700] Pump anchored to player: %.1fMB (MaxCached was %.1fMB)", float64(aligned)/(1<<20), float64(resumeOffset)/(1<<20)))
				resumeOffset = aligned
			}
		} else if playerOff < 0 && resumeOffset > 0 {
			// New handle: reset stale MaxCachedOffset unless warmup is active and covers the range.
			// If resumeOffset >= warmup.FileSize, pump skip cannot fire → dead zone in raCache.
			warmupCoverage := int64(0)
			if h.usesWarmup && warmup.DiskWarmup != nil && h.hash != "" {
				warmupCoverage = warmup.DiskWarmup.GetAvailableRange(h.hash, h.fileID)
			}
			if warmupCoverage == 0 || resumeOffset >= warmup.FileSize {
				logger.Info(fmt.Sprintf("[V700] New handle: reset stale MaxCachedOffset %.1fMB → 0", float64(resumeOffset)/(1<<20)))
				resumeOffset = 0
			}
		}

		// Anchor pump to player position on resume to eliminate anacrolix priority competition.
		{
			chunkSize := raCache.ChunkSize(h.path)
			if raV310 := atomic.LoadInt64(&h.lastOff); raV310 > 0 && resumeOffset+chunkSize < raV310 {
				pumpStartV310 := (raV310 / chunkSize) * chunkSize
				logger.Info(fmt.Sprintf("[V310] Resume anchor: pump start → %dMB (player at %dMB)", pumpStartV310/(1024*1024), raV310/(1024*1024)))
				resumeOffset = pumpStartV310
			}
		}

		// Only a handle with no position yet takes the pump's start as its own: a started pump
		// (the watchdog starts one from its own goroutine) leaves a player's position alone.
		if resumeOffset > 0 {
			atomic.CompareAndSwapInt64(&h.lastOff, -1, resumeOffset)
		}

		pumpStart := resumeOffset
		capturedState := sharedState
		safeGo(func() {
			h.nativePump(pumpCtx, pumpReader, pumpStart, capturedState)
		})
		return true
	default:
		// If slots are full, it will fall back to per-request slots in Read
		logger.Info(fmt.Sprintf("[MasterSemaphore] Limit reached, %s will use Fallback mode", filepath.Base(h.path)), "file", filepath.Base(h.path))
		return false
	}
}

// A rejected reader never reaches nativePump's cleanup. Close it outside
// pumpCreationMu and return its reserved slot.
func (s *NativePumpState) discardUnpublished() {
	<-masterDataSemaphore
	s.cancel()
	if s.reader != nil {
		_ = s.reader.Close()
	}
}

// Reader creation can overlap stop or removal. Publish under the same
// locks that fence this handle and its playback state, without doing I/O.
func (h *MkvHandle) publishPump(sharedState *NativePumpState, recovered bool, pieceLen int64) bool {
	return h.publishPumpFor(sharedState, recovered, pieceLen, nil)
}

func (h *MkvHandle) publishPumpFor(sharedState *NativePumpState, recovered bool, pieceLen int64, first *firstPump) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.forceClosed || h.released.Load() {
		return false
	}
	if raw, ok := app.playbackRegistry.Load(h.path); ok {
		ps := raw.(*PlaybackState)
		ps.mu.RLock()
		defer ps.mu.RUnlock()
		if ps.IsStopped || first != nil && (first.ps != ps || !first.confirmedLocked(h.hash) || !h.firstPumpReaderLocked()) {
			return false
		}
	} else if first != nil {
		return false
	}
	// A delayed start may arrive after a header or index probe. Arm
	// correction before publishing this new primary pump to Read. A
	// saved position can still replace the unknown offset below.
	if recovered && h.isPrimaryHandle.Load() && !h.streamedOnce.Load() {
		if off := h.followOff(); off <= resumeHeaderLimit || off >= h.size-tailProbeZoneSize(h.size) {
			sharedState.resumeTarget.Store(unknownResumeTarget)
		}
	}
	// Both Open and read upgrades publish here. A shared pump may outlive
	// its creator, so retain its source before another handle can attach.
	sharedState.ram = h.ram.Retain()
	if sharedState.ram.Stale() {
		sharedState.ram.Release()
		return false
	}
	if _, loaded := app.activePumps.LoadOrStore(h.path, sharedState); loaded {
		sharedState.ram.Release()
		return false
	}
	notePathFile(h.path, h.hash, h.fileID)
	if pieceLen > 0 {
		raCache.SetPieceLen(h.path, pieceLen)
	}
	h.hasSlot.Store(true)
	h.refDropped.Store(false)
	h.nativeReader = sharedState.reader
	h.pumpCancel = sharedState.cancel
	h.pumpState = sharedState
	return true
}

// nativePump reads continuously from the Native pipe and fills raCache.
// sharedState guards against orphan-delete in defer. pumpReader is captured by the caller
// so a concurrent Release cannot nil it out from under the goroutine.
func (h *MkvHandle) nativePump(ctx context.Context, pumpReader streamReader, startOffset int64, sharedState *NativePumpState) {
	defer sharedState.ram.Release()
	// The master slot must be returned on every exit, including the early return below.
	// It used to be released only by the teardown defer, which the nil-reader return path
	// never reached, leaking one slot per event.
	defer func() {
		if h.hasSlot.Load() {
			select {
			case <-masterDataSemaphore:
			default:
			}
			h.hasSlot.Store(false)
		}
	}()

	if pumpReader == nil {
		logger.Info(fmt.Sprintf("[Pump] reader is nil at startup for %s", filepath.Base(h.path)), "file", filepath.Base(h.path))
		// The pump never ran: do not leave its entry registered (it would count as a stream and
		// stay a zombie). Only our own entry; a replacement pump keeps its place.
		app.activePumps.CompareAndDelete(h.path, sharedState)
		return
	}

	// ctx is checked only at the top of the loop; without this a cancelled pump blocked in
	// ReadAt keeps its slot and keeps downloading until the stream times out.
	// Adapted from upstream Tiramisu 2c6300e.
	stopInterruptOnCancel := context.AfterFunc(ctx, pumpReader.Interrupt)
	defer stopInterruptOnCancel()

	// reachedEOF is set where the loop sees the end of the file, to tell that normal end from an
	// early exit: V306 used to warn on both. Adapted from upstream Tiramisu c32cd25.
	reachedEOF := false
	defer func() {
		// V306: a pump that exits during confirmed healthy playback before the end of the file
		// is unexpected (I/O error, cancellation, interrupt). Log for diagnosis.
		pumpExitedHealthy := false
		if val, ok := app.playbackRegistry.Load(h.path); ok {
			if ps, ok := val.(*PlaybackState); ok && ps.GetStatus() {
				pumpExitedHealthy = true
			}
		}

		// The pacer's records follow the pump state, whoever deleted its entry.
		fillPace.Forget(sharedState)

		h.mu.Lock()
		// Only delete if our sharedState is still the registered one (prevents pump A's defer from deleting pump B).
		if app.activePumps.CompareAndDelete(h.path, sharedState) {
			// Purge the adaptive chunk size set at this pump's start (SetPieceLen, main.go:1075):
			// otherwise pieceLens keeps growing with entries for paths no pump is streaming
			// anymore, and a future pump for the same path with a different piece length would
			// see the stale entry via ChunkSize() until a fresh SetPieceLen call overwrites it.
			// A pump that ended at the end of the file leaves it: the watchdog reads the chunk size
			// to tell that end from a missing pump, and the next pump overwrites it at its start.
			if !reachedEOF {
				raCache.ClearPieceLen(h.path)
			}
		}

		if pumpExitedHealthy && reachedEOF {
			logger.Info(fmt.Sprintf("[V306] Pump reached end of file during playback for %s: download complete", filepath.Base(h.path)), "file", filepath.Base(h.path))
		} else if pumpExitedHealthy {
			logger.Warn(fmt.Sprintf("[V306] WARNING: pump goroutine exited during healthy playback for %s — priority preserved via IsHealthy", filepath.Base(h.path)), "file", filepath.Base(h.path))
		}

		// The master slot is released by the defer installed at the top of nativePump.
		_ = pumpReader.Close() // read-only reader
		h.mu.Unlock()
		logger.Info(fmt.Sprintf("[V239] Native Pump Goroutine Ended: %s", filepath.Base(h.path)), "file", filepath.Base(h.path))
	}()

	if h.hash == "" {
		// Late hash resolution for handles where Open() didn't complete it.
		if hash, fileID, err := resolveTargetFile(h.url, h.size, h.path); err == nil {
			h.mu.Lock()
			if h.ram != nil && !h.ram.Bind(hash, fileID, h.size) {
				h.mu.Unlock()
				return
			}
			h.hash = hash
			h.fileID = fileID
			h.holdFile(hash, fileID)
			h.mu.Unlock()
			pruneRolling(h.path)
			logger.Info(fmt.Sprintf("[Pump] Late resolution success: %s", hash[:8]), "hash", hash[:8])
		} else {
			logger.Warn(fmt.Sprintf("[Pump] Warning: hash empty for %s, warmup disabled", filepath.Base(h.path)), "file", filepath.Base(h.path))
		}
	}

	// V752: starvation watchdog state — sliding 10s window + last revival time.
	var watchSamples []watchSample
	lastRevival := time.Now().Add(-time.Hour)

	chunkSize := raCache.ChunkSize(h.path)

	// Track bytes pumped in this session for the Grace Period Boost
	pumpedBytes := int64(0)
	// Align startOffset to chunk boundary
	offset := (startOffset / chunkSize) * chunkSize
	sharedState.startOff.Store(offset)
	sharedState.startedAt.Store(fillPace.clock.Now().UnixNano())
	var gaps pumpGap

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if sharedState.ram.Stale() {
			return
		}

		// Re-read chunkSize each iteration for consistency with raCache's own lookups - not
		// because it can change mid-pump. SetPieceLen is called exactly once, at pump start
		// (main.go:1084), only if metadata is already resolved at that moment; if not, this
		// stays at the ReadAheadBase fallback for the pump's entire lifetime. No late-binding path
		// exists today - if one is ever added, chunkKey's offset/chunkSize indexing means a
		// mid-pump size change must purge that path's existing raCache entries first, or stale
		// keys orphan and double-cache.
		chunkSize = raCache.ChunkSize(h.path)

		// Release idle slot: confirmed playback gets 2h, background scans get 45s.
		// Check all handles for this path, not just the pump creator.
		lastAct := time.Time{}
		app.activeHandles.Range(func(key, value interface{}) bool {
			handle := key.(*MkvHandle)
			if handle.path == h.path {
				handle.mu.Lock()
				if handle.lastActivityTime.After(lastAct) {
					lastAct = handle.lastActivityTime
				}
				handle.mu.Unlock()
			}
			return true
		})
		// Fallback to pump creator's activity if no active handles found
		if lastAct.IsZero() {
			h.mu.Lock()
			lastAct = h.lastActivityTime
			h.mu.Unlock()
		}

		timeoutLimit := 45 * time.Second
		playbackConfirmedOrInferred := false
		if val, ok := app.playbackRegistry.Load(h.path); ok {
			if ps, ok := val.(*PlaybackState); ok {
				if ps.GetStatus() {
					timeoutLimit = 2 * time.Hour
					playbackConfirmedOrInferred = true
				} else if ps.IsInferredPlayback() {
					timeoutLimit = 10 * time.Minute // V750: Inferred playback
					playbackConfirmedOrInferred = true
				}
			}
		}

		if time.Since(lastAct) > timeoutLimit {
			logger.Info(fmt.Sprintf("[V262] Idle timeout (%v) for %s - yielding slot", timeoutLimit, filepath.Base(h.path)), "timeout_limit", timeoutLimit, "file", filepath.Base(h.path))
			return
		}

		// A persisted position is an estimate. Correct it once even when
		// the first playback read is inside the ordinary jump thresholds.
		pending := sharedState.resumeTarget.Load()
		if pending > 0 {
			offset = sharedState.resumeTarget.Swap(0) / chunkSize * chunkSize
			pumpedBytes = 0
			watchSamples = watchSamples[:0]
		}

		// Sync to primary handles only; secondary metadata probes cause false 10GB+ jumps.
		now := time.Now()
		playerOff := primaryFollowOffset(h.path)

		// Both seek directions use the same stream membership as lead pacing.
		b := currentPumpBudget(h.path)
		playing, share := b.playing, b.share(gc().ReadAheadBudget, chunkSize)
		sharedState.seekShare.Store(share)
		if playerOff-offset > min(share, maxSeekGap) {
			jumpTo := (playerOff / chunkSize) * chunkSize
			if jumpTo < 0 {
				jumpTo = 0
			}
			logger.Info(fmt.Sprintf("[V284] Pump jump: %dMB → %dMB (player at %dMB, gap %dMB)", offset/(1024*1024), jumpTo/(1024*1024), playerOff/(1024*1024), (playerOff-offset)/(1024*1024)))
			offset = jumpTo
			pumpedBytes = 0                 // reset grace period so throttle doesn't fire immediately
			watchSamples = watchSamples[:0] // V752: fresh window after jump — rates across a jump are meaningless
		} else if pumpStrandedAhead(offset, playerOff, share) {
			// V754: the snap above only fires forward, so a pump anchored past the player could
			// never rejoin it — the hard limit parked it in a 100ms sleep for the
			// whole session while every read fell through to blocking FetchBlock.
			jumpTo := (playerOff / chunkSize) * chunkSize
			if jumpTo < 0 {
				jumpTo = 0
			}
			logger.Info(fmt.Sprintf("[V754] Pump re-anchor (stranded ahead): %dMB → %dMB (player at %dMB, lead %dMB)", offset/(1024*1024), jumpTo/(1024*1024), playerOff/(1024*1024), (offset-playerOff)/(1024*1024)))
			offset = jumpTo
			pumpedBytes = 0
			watchSamples = watchSamples[:0]
		}

		// Reader budget: park, never cancel, while the next chunk is refused. The engine reader
		// stays open and unread (the state of the lead-limit park below); a confirmation
		// resumes the pump with no recovery, and the exits above and the context still run.
		if budgetBlocksFetch(h.path, offset, chunkSize, h.size) {
			watchSamples = watchSamples[:0]
			time.Sleep(100 * time.Millisecond)
			continue
		}

		// V752: starvation watchdog — revive a pump that crawls below the player's
		// consumption rate while its lead is thin, without waiting for a player seek.
		// A blocked read inside pumpChunkWithBudget cannot evaluate here; fetch timeouts
		// (p95/hedge scale) return control to the loop and the next iteration fires.
		sharedState.pumpOff.Store(offset)
		watchSamples = append(watchSamples, watchSample{t: now, offset: offset, playerOff: playerOff})
		if len(watchSamples) > 16 {
			watchSamples = watchSamples[len(watchSamples)-16:] // V752: size-bounded ring — sparse crawls must survive in the window
		}
		if len(watchSamples) >= 2 {
			first, lastS := watchSamples[0], watchSamples[len(watchSamples)-1]
			elapsed := lastS.t.Sub(first.t).Seconds()
			if elapsed >= 9 {
				pumpRate := float64(lastS.offset-first.offset) / elapsed
				playerRate := float64(lastS.playerOff-first.playerOff) / elapsed
				if shouldFireStarvationRevival(playbackConfirmedOrInferred, offset-playerOff, pumpRate, playerRate, now.Sub(lastRevival)) {
					// Same core as V286b: Interrupt unblocks the in-flight chunk read and
					// the retry path re-issues it with fresh peer selection; ResetShield
					// clears adaptive state. interruptPending prevents cascade with seeks.
					if ps := sharedState; !ps.interruptPending.Swap(true) {
						noteSubtitlePassPressure()
						// pumpReader, not h.nativeReader: Release nils the field while the pump
						// keeps its captured copy alive, so the field can be nil right here.
						pumpReader.Interrupt()
						torrstor.ResetShield()
						lastRevival = now
						watchSamples = watchSamples[:0]
						logger.Info(fmt.Sprintf("[StarvationWatchdog] Revival: pump %dMB vs player %dMB (rates %.1f/%.1f MB/s) — interrupt+shield reset", offset/(1<<20), playerOff/(1<<20), pumpRate/(1<<20), playerRate/(1<<20)))
					}
				}
			}
		}

		// Throttle background pump after 64MB grace period.
		if pumpedBytes > 64*1024*1024 {
			isHealthy := false
			if val, ok := app.playbackRegistry.Load(h.path); ok {
				if ps, ok := val.(*PlaybackState); ok && (ps.GetStatus() || ps.IsInferredPlayback()) {
					isHealthy = true
				}
			}

			if !isHealthy {
				// Throttle background tasks: 150ms delay between 16MB chunks.
				time.Sleep(150 * time.Millisecond)
			}
		}

		if playbackConfirmedOrInferred && gaps.repair(ctx, h, sharedState, offset, chunkSize, playerOff, share) {
			continue
		}
		stop, nextOffset := h.pumpChunkWithBudget(pumpReader, offset, chunkSize, playerOff, playing, share, sharedState.ram)
		if stop {
			// Transient errors (seek interrupt, reconnect, piece timeout): retry until genuine EOF.
			if offset < h.size {
				time.Sleep(200 * time.Millisecond)
				// V286b: reset after each interrupt so subsequent seeks can fire Interrupt()
				// and ResetShield() again. Without this, interruptPending stays true for the
				// pump's entire lifetime after the first seek.
				sharedState.interruptPending.Store(false)
				continue
			}
			if pumpEOFHook != nil {
				pumpEOFHook()
			}
			// The primary is still far from the end (it went to the tail for its index and came
			// back, say): the pump goes with it rather than end behind it.
			eofLead := currentPumpBudget(h.path).leadLimit(gc().ReadAheadBudget, chunkSize)
			if to, ok := eofReanchor(primaryFollowOffset(h.path), h.size, eofLead, chunkSize); ok {
				logger.Info(fmt.Sprintf("[V306] Pump reached EOF ahead of the player; re-anchoring to %dMB (player at %dMB): %s", to/(1024*1024), primaryFollowOffset(h.path)/(1024*1024), filepath.Base(h.path)), "file", filepath.Base(h.path))
				offset = to
				pumpedBytes = 0
				watchSamples = watchSamples[:0]
				sharedState.interruptPending.Store(false)
				continue
			}
			reachedEOF = true
			return // genuine EOF
		}

		pumpedBytes += (nextOffset - offset)
		offset = nextOffset
		sharedState.pumpOff.Store(offset)
	}
}

// pumpEOFHook is a test seam: it runs where a pump that read to the end of the file decides
// between ending and re-anchoring, with the player free to have moved since the loop's last look.
var pumpEOFHook func()

// primaryFollowOffset is where the primary handles of path are playing: the offset the pump
// follows (the largest of them, 0 when there is none).
func primaryFollowOffset(path string) int64 {
	off, _ := primaryFollowOffsetFound(path)
	return off
}

// primaryFollowOffsetFound is primaryFollowOffset plus whether a primary handle exists at all,
// which 0 alone cannot tell from a player at the start of the file. Read only.
func primaryFollowOffsetFound(path string) (int64, bool) {
	var playerOff int64
	found := false
	app.activeHandles.Range(func(key, _ interface{}) bool {
		handle := key.(*MkvHandle)
		if handle.path == path && handle.isPrimaryHandle.Load() {
			found = true
			if off := handle.followOff(); off > playerOff {
				playerOff = off
			}
		}
		return true
	})
	return playerOff, found
}

// followOff keeps the pump at playback during a header or tail index probe.
func (h *MkvHandle) followOff() int64 {
	if hold := h.tailHold.Load(); hold > 0 {
		return hold
	}
	off := atomic.LoadInt64(&h.lastOff)
	if off <= resumeHeaderLimit {
		if hold := h.resumeFollow.Load(); hold > 0 {
			return hold
		}
	}
	return off
}

// playbackIsLive reports whether the file has a confirmed or inferred playback: a scan's
// pump follows its reads wherever they go, as it always did.
func (h *MkvHandle) playbackIsLive() bool { return pathPlaybackLive(h.path) }

// pathPlaybackLive is the predicate behind playbackIsLive, for a path with no handle at hand.
func pathPlaybackLive(path string) bool {
	if val, ok := app.playbackRegistry.Load(path); ok {
		if ps, ok := val.(*PlaybackState); ok {
			return ps.GetStatus() || ps.IsInferredPlayback()
		}
	}
	return false
}

// noteTailHold keeps the pump with the player while the player's handle reads the file's
// index at the tail (the Cues of an MKV): a read that jumps from outside the tail zone into
// it holds the handle's follow offset at where it came from, until it comes back out or reads
// the tail like a player (primaryProofReads sequential streaming reads). Without it the pump
// jumped to the end of the file after the first index read, finished there, and the player,
// back at its position, was left to demand fetches. A sequential run into the tail zone (the
// playback reaching the end) never holds.
func (h *MkvHandle) noteTailHold(prevOff, off int64, readLen int) {
	if h.size <= 0 {
		return
	}
	tailStart := h.size - tailProbeZoneSize(h.size)
	if off < tailStart {
		h.tailHold.Store(0)
		h.tailRun.Store(0)
		return
	}
	cfg := gc()
	sequential := prevOff >= tailStart && off > prevOff && off-prevOff <= int64(readLen)+cfg.SequentialTolerance
	if h.tailHold.Load() > 0 {
		if sequential && int64(readLen) >= cfg.StreamingThreshold/4 {
			if h.tailRun.Add(1) >= primaryProofReads {
				h.tailHold.Store(0)
				h.tailRun.Store(0)
			}
		} else {
			h.tailRun.Store(0)
		}
		return
	}
	if prevOff > 0 && prevOff < tailStart && (off < prevOff || off-prevOff > int64(readLen)+cfg.SequentialTolerance) && h.playbackIsLive() {
		h.tailRun.Store(0)
		h.tailHold.Store(prevOff)
	}
}

// chunkWithinLead is the pump's hard limit: the chunk at offset may be read while it starts
// no more than lead past the player.
func chunkWithinLead(offset, playerOff, lead int64) bool {
	return offset-playerOff <= lead
}

// pumpAtEnd reports whether the player is where the pump may read the file's last chunk: the
// end of the file is then where the pump belongs, and a pump that ended there ended for good.
// It is the hard limit applied to the last chunk, so the pump, eofReanchor and the watchdog
// share one boundary.
func pumpAtEnd(playerOff, size, lead, chunkSize int64) bool {
	if size <= 0 || chunkSize <= 0 {
		return true
	}
	return chunkWithinLead(((size-1)/chunkSize)*chunkSize, playerOff, lead)
}

// eofReanchor decides what a pump that reached the end of the file does: when the player is
// short of the end (not pumpAtEnd) the pump has left it behind and restarts at the player's
// chunk; otherwise the end of the file is where the pump belongs.
func eofReanchor(playerOff, size, lead, chunkSize int64) (int64, bool) {
	if playerOff <= 0 || chunkSize <= 0 || pumpAtEnd(playerOff, size, lead, chunkSize) {
		return 0, false
	}
	return (playerOff / chunkSize) * chunkSize, true
}

// dropOrphanedPumpRef frees the pump reference of a handle that attached to a pump which is
// no longer the registered one (it ended, or another handle started its successor): such a
// handle kept hasSlot and the dead pump's reader, so no read path ever started or joined a
// pump and the player ran on demand fetches, its seeks interrupting a reader nobody pumps
// with. Only an attached handle (isWatching) owns no master slot; a creator returns its own
// when its pump ends. The next steps of Read then attach or start a pump as for any handle.
func (h *MkvHandle) dropOrphanedPumpRef() {
	registered := func() *NativePumpState {
		val, ok := app.activePumps.Load(h.path)
		if !ok {
			return nil
		}
		ps, _ := val.(*NativePumpState)
		return ps
	}
	h.mu.Lock()
	own := h.pumpState
	h.mu.Unlock()
	if cur := registered(); cur != nil && cur == own {
		return
	}
	pumpCreationMu.Lock() // a creator registers its pump under this lock, after taking hasSlot
	defer pumpCreationMu.Unlock()
	h.mu.Lock()
	if !h.isWatching || !h.hasSlot.Load() || (registered() != nil && registered() == h.pumpState) {
		h.mu.Unlock()
		return
	}
	h.hasSlot.Store(false)
	h.isWatching = false
	h.pumpState = nil
	h.nativeReader = nil
	h.pumpCancel = nil
	h.refDropped.Store(true)
	h.mu.Unlock()
	h.uncountOpen()
	logger.Info(fmt.Sprintf("[V264] Pump gone: handle drops its stale pump reference: %s", filepath.Base(h.path)), "file", filepath.Base(h.path))
}

// pumpLeadLimit caps the pump's lead so the player stays inside the raCache window. The cache
// holds the last `budget` bytes the pump wrote, i.e. [pumpOff-budget, pumpOff]; the pump stops
// only once diff EXCEEDS the limit, so its settled lead is limit+chunkSize. With limit == budget
// the player sits a whole chunk below the window and every read on that edge misses (Lucky
// S01E04, 2026-08-22: pump-off pinned at 272MB against a 256MB cache, 40 consecutive stalls).
// Reserving three chunks leaves two of margin after the overshoot. Budget and chunkSize are both
// user-configurable, so the margin is derived, never hardcoded; a budget too small to hold it
// keeps the old behaviour rather than starving the lead.
func pumpLeadLimit(budget, chunkSize int64) int64 {
	if budget <= 0 || chunkSize <= 0 {
		return budget
	}
	slack := 3 * chunkSize
	if slack > budget/2 {
		slack = budget / 2
	}
	lead := budget - slack
	if lead < chunkSize {
		lead = chunkSize
	}
	if lead > budget {
		lead = budget
	}
	return lead
}

// minLeadShare is the least a stream's share of the read-ahead budget may shrink to. Below
// it a pump would hold too thin a lead to ride out one slow piece; with enough streams the
// shares then add up to more than the budget, the old overcommit, but only past that point.
const minLeadShare = 32 << 20

// pumpBudget counts playing pumps for pacing and separately accounts for
// unread cache entries that still belong to players whose pumps have ended.
type pumpBudget struct {
	playing, streams, reserved int64
}

// currentPumpBudget samples the pump registry once. Use that same membership
// when finding tails: a pump ending between the walks must count either as a
// pump or as retained bytes. Skip the prospective pump's own path (watchdog).
func currentPumpBudget(except string) pumpBudget {
	// Read only atomic positions and immutable handle fields. Deduplicate
	// before consulting playback state or taking a cache shard's read lock.
	type tail struct{ off, size int64 }
	tails := make(map[string]tail)
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.path == except || h.released.Load() || !h.isPrimaryHandle.Load() {
			return true
		}
		off := h.followOff()
		if off >= 0 && off < h.size {
			if prior, ok := tails[h.path]; !ok || off < prior.off {
				tails[h.path] = tail{off, h.size}
			}
		}
		return true
	})
	var b pumpBudget
	counted := false
	app.activePumps.Range(func(k, _ any) bool {
		path := k.(string)
		delete(tails, path)
		if pathPlaybackLive(path) {
			b.playing++
			b.streams += int64(max(0, len(playbackOffsets(path))-1))
			if path == except {
				counted = true
			}
		}
		return true
	})
	// A scan or a prospective restart takes the share of one more stream,
	// but pacing only counts actual playing pumps.
	b.streams += b.playing
	if except != "" && !counted {
		b.streams++
	}
	for path, t := range tails {
		if pathPlaybackLive(path) {
			b.reserved += raCache.RetainedBytes(path, t.off, t.size)
		}
	}
	return b
}

// available keeps the existing progress floor even for a single remaining
// pump when tails occupy nearly all RAM. The configured budget still bounds
// the floor. Eviction, not the lead cap, enforces the cache's total size.
func (b pumpBudget) available(budget, chunkSize int64) int64 {
	floor := min(budget, max(minLeadShare, 2*chunkSize))
	return max(budget-b.reserved, floor)
}

func (b pumpBudget) share(budget, chunkSize int64) int64 {
	return leadShare(b.available(budget, chunkSize), b.streams, chunkSize)
}

func (b pumpBudget) leadLimit(budget, chunkSize int64) int64 {
	return streamLeadLimit(b.available(budget, chunkSize), b.streams, chunkSize)
}

// leadBudget is one stream's share of the remaining read-ahead budget.
// Eviction uses a separate share across paths with a player, preferring
// chunks at or beyond that distance before comparing each path's holdings.
func leadBudget(budget, streams int64) int64 {
	if streams <= 1 || budget <= 0 {
		return budget
	}
	return max(budget/streams, min(minLeadShare, budget))
}

// leadShare is the share pumpLeadLimit works from: leadBudget, but never under two chunks
// (or the whole budget, if that is smaller) so a crowded cache still lets a pump hold a chunk
// ahead of its player.
func leadShare(budget, streams, chunkSize int64) int64 {
	share := leadBudget(budget, streams)
	if streams > 1 && chunkSize > 0 {
		share = max(share, min(budget, 2*chunkSize))
	}
	return share
}

// streamLeadLimit is the lead one pump may hold with `streams` pumps alive.
func streamLeadLimit(budget, streams, chunkSize int64) int64 {
	return pumpLeadLimit(leadShare(budget, streams, chunkSize), chunkSize)
}

func pumpUnderPressure(diff, share int64) bool {
	return diff < share*20/100
}

// pumpChunkWithBudget reads one chunk using the loop's snapshot of playing pumps and RAM.
func (h *MkvHandle) pumpChunkWithBudget(r streamReader, offset, chunkSize, playerOff, playing, share int64, source *readahead.Source) (stop bool, nextOffset int64) {
	// Don't pump beyond file size
	if offset >= h.size {
		return true, offset
	}

	// The hard and soft limits and the playback pressure threshold use
	// the same share as the stranded-pump check in this iteration.
	leadLimit := pumpLeadLimit(share, chunkSize)
	diff := offset - playerOff

	if !chunkWithinLead(offset, playerOff, leadLimit) {
		// Hard limit reached: Wait for player to advance.
		time.Sleep(100 * time.Millisecond)
		return false, offset
	}

	if diff > (leadLimit * 7 / 10) {
		// Soft limit (70%): Slow down gradually.
		sleepMs := (diff - (leadLimit * 7 / 10)) / (1024 * 1024)
		if sleepMs > 50 {
			sleepMs = 50
		}
		if sleepMs > 0 {
			time.Sleep(time.Duration(sleepMs) * time.Millisecond)
		}
	}

	// Playback pressure: the pump's lead over the player has worn thin (opposite end of the same
	// diff/budget signal used to throttle above). Extends tail-hedging into steady-state playback
	// via the same mechanism already used for warmup - see SetPlaybackPressure. Called on every
	// chunk like SetWarmupActive already is; both just store atomics, cheap either way.
	if h.hash != "" {
		if tr := torr.PeekTorrent(h.hash); tr != nil && tr.Torrent != nil {
			tr.Torrent.SetPlaybackPressure(pumpUnderPressure(diff, share), offset)
		}
	}

	end := offset + chunkSize
	if end > h.size {
		end = h.size
	}

	// Coverage-aware skip-check: must cover the WHOLE [offset, end-1] range, not just probe the
	// first byte. A single-byte probe would still hit after a partial Put (see the drift fix
	// below), letting the pump skip a chunk that's only partially cached and leave a hole.
	// Covered() does the check without copying; this is the common path in steady-state
	// playback, so only pay for Get()'s up-to-16MB defensive copy when DiskWarmup actually
	// needs the bytes.
	if raCache.Covered(h.path, offset, end-1) {
		if h.usesWarmup && warmup.DiskWarmup != nil && h.hash != "" && offset <= warmup.FileSize {
			if data := raCache.GetSource(h.path, offset, end-1, source); data != nil {
				warmup.DiskWarmup.WriteSizedChunk(h.hash, h.fileID, data, offset, h.size)
			}
		}
		return false, offset + chunkSize
	}

	if rollingCovered(h.path, source, offset, end) {
		return false, offset + chunkSize
	}

	// Skip warmup zone during initial play (SSD serves 0-80MB); pump jumps ahead to pre-fill raCache.
	// Gated on stateWarmup to avoid skip on resume/seek.
	if h.usesWarmup && warmup.DiskWarmup != nil && h.hash != "" && h.state.Load() == stateWarmup {
		warmupCoverage := warmup.DiskWarmup.GetAvailableRange(h.hash, h.fileID)
		if warmupCoverage >= offset+chunkSize {
			return false, offset + chunkSize
		}
	}

	// Fill pacing: with two or more playing pumps, the bulk beyond the must-serve margin
	// draws from a shared token bucket, but only for a chunk that will be read (the skip
	// checks above are free). A denied draw parks like the hard limit and returns, so the
	// loop's jump, re-anchor and watchdog logic keeps running. Alone, nothing here runs.
	ps := pumpStateFor(h.path)
	denied, drawn := h.paceGate(ps, playing, offset, chunkSize, playerOff, leadLimit)
	if denied {
		return false, offset
	}
	// settle gives a draw back for the bytes of the chunk that were not read.
	settle := func(read int64) {
		if drawn {
			fillPace.Refund(min(chunkSize-read, paceBurst(chunkSize)))
		}
	}

	// Use buffer from pool to reduce allocations
	bufPtr := borrowReadBuffer(loanPump)
	defer returnReadBuffer(loanPump, bufPtr)

	write := raCache.BeginWrite(h.path, offset, end, source)
	defer write.Release()
	n, err := r.ReadAt((*bufPtr)[:end-offset], offset)
	countEngineReadAhead(n)
	if n > 0 {
		if write.Store((*bufPtr)[:n]) {
			noteFillAttributed(h.path, offset, int64(n), h.size)
		} else {
			fetchMetrics.discarded[loanPump].Add(1)
		}
		h.paceAfterRead(ps, playing, offset, int64(n), chunkSize, playerOff, leadLimit)
		if h.usesWarmup && warmup.DiskWarmup != nil && h.hash != "" && offset <= warmup.FileSize {
			warmup.DiskWarmup.WriteSizedChunk(h.hash, h.fileID, (*bufPtr)[:n], offset, h.size)
		}
	}

	settle(int64(n))
	if err != nil {
		return true, offset + int64(n)
	}

	// A short read (fewer bytes than requested, err==nil) happens when a stream hiccup gets
	// silently converted to (n, nil) upstream (see native.go ReadAt's ErrUnexpectedEOF handling).
	// Continuing from offset+n would leave the pump mid-chunk permanently: every Put/skip-check
	// keys off ChunkSize-aligned offsets, so an unaligned continuation drifts off the chunk grid
	// for the rest of the pump's lifetime, turning every future chunk boundary into a cache miss.
	// Snap forward to the next chunk boundary instead; the small gap this skips is filled on demand
	// by FUSE reads landing in it (native.go's ReadAt handles both small and large forward jumps).
	got := offset + int64(n)
	if int64(n) < end-offset {
		return false, (got/chunkSize + 1) * chunkSize
	}
	return false, got
}

// Keep the single-player seek threshold at most the former 2 GiB budget,
// even when extra RAM is available for concurrent streams.
const maxSeekGap = 2 << 30

// shouldInterruptForSeek returns true for genuine seeks beyond budget.
// Ignores: new handles (prevOff<=0), Samba header probes (off==0), sequential reads.
func shouldInterruptForSeek(prevOff, off, budget int64) bool {
	if prevOff <= 0 || off == 0 {
		return false
	}
	return off > prevOff+budget || prevOff > off+budget
}

// tailProbeZoneSize returns the adaptive tail-probe zone size for a file of the given size:
// 5%, clamped to [64MB, 2GB]. Shared by the LastSeekOff
// write-site guard, and the ResumeAnchor seed-site guard - a single scanner probe reading MKV
// Cues near the end of a file must never look like a real playback position to any of them.
// promoteIfStreaming marks a handle primary once it has proven it is the player: several
// consecutive sequential reads of streaming size. The pump syncs to primary handles only, and
// during steady playback the real reader is usually an attached (secondary) handle - the
// nominal primary can be an idle probe holding the first reference, so the pump follows the
// wrong offset and the player is served by FetchBlock (Soulm8te, 2026-08-19: 29 attaches, all
// primary=false, only a seek recovered it by forcing a refCount 0->1 reconnect).
//
// Promotion is monotonic and never recomputed per tick, unlike the freshness heuristic reverted
// in 6ae20c9: the pump takes the MAX of the primaries' offsets, so a promotion can only raise
// that value, never drag it backwards - which is what produced the jump/re-anchor thrashing.
// Tail-zone reads never count: an EOF probe must not be able to pull the pump to the end.
// advanceProvesStreaming reports whether one read looks like the player moving forward through
// the file: streaming-sized, sequential from the previous read, and outside the tail probe zone.
// The size floor is a quarter of StreamingThreshold so Synology's 64KB CIFS reads still count.
func advanceProvesStreaming(prevOff, off, readLen, size, tolerance, streamingThreshold int64) bool {
	return off < size-tailProbeZoneSize(size) && streamingStep(prevOff, off, readLen, tolerance, streamingThreshold)
}

func streamingStep(prevOff, off, readLen, tolerance, streamingThreshold int64) bool {
	if prevOff < 0 || off <= prevOff || readLen <= 0 {
		return false
	}
	if off-prevOff > readLen+tolerance {
		return false
	}
	return readLen >= streamingThreshold/4
}

const primaryProofReads = 3 // consecutive sequential reads before a handle drives the pump

func (h *MkvHandle) promoteIfStreaming(prevOff, off int64, readLen int) {
	cfg := gc()
	advance := advanceProvesStreaming(prevOff, off, int64(readLen), h.size, cfg.SequentialTolerance, cfg.StreamingThreshold)
	// Continue a proven reader through the tail without granting any new
	// proof there. A jump to the index breaks the streak as before.
	continuing := !advance && h.seqRun.Load() >= secondaryProof && h.tailHold.Load() == 0 &&
		streamingStep(prevOff, off, int64(readLen), cfg.SequentialTolerance, cfg.StreamingThreshold)
	if !advance && !continuing {
		h.seqRun.Store(0)
		h.sequentialBytes.Store(0)
	} else if advance {
		h.sequentialBytes.Add(min(int64(readLen), off-prevOff))
		if h.seqRun.Add(1) >= primaryProofReads {
			h.streamedOnce.Store(true)
		}
	}
	if h.isPrimaryHandle.Load() || h.hash == "" || prevOff < 0 {
		return
	}
	if !advance && !continuing {
		h.seqAdvances.Store(0)
		return
	}
	if advance {
		h.seqAdvances.Add(1)
	}
	if h.seqAdvances.Load() < primaryProofFor(off, primaryOffsetFor(h.path, h), cfg.ReadAheadBudget) {
		return
	}
	// Only during real playback: a background scan reads sequentially too, and outside a
	// confirmed session there is no player for the pump to follow anyway.
	val, ok := app.playbackRegistry.Load(h.path)
	if !ok {
		return
	}
	ps, ok := val.(*PlaybackState)
	if !ok || !(ps.GetStatus() || ps.IsInferredPlayback()) {
		return
	}
	// A second sequential reader (a media analysis, a thumbnail pass) must not take the pump
	// from a player that is watching. Adapted from upstream Tiramisu 49533ee.
	if inc := activeStreamingPrimary(h.path, h); inc != nil && h.defersTo(inc, ps.sessionStartedAt()) {
		return
	}
	becomePrimary(h, promoteSequentialReads, off, h.seqAdvances.Load())
}

func tailProbeZoneSize(size int64) int64 {
	zone := size / 20 // 5%
	if zone < 64*1024*1024 {
		zone = 64 * 1024 * 1024
	}
	if zone > 2*1024*1024*1024 {
		zone = 2 * 1024 * 1024 * 1024
	}
	return zone
}

// shouldServeTailFromSSD reports whether a read at offset off (file size size) can be
// served from the tail warmup file (the last tailWarmupSize bytes). Pure gate for the
// Read() path: ReadTail itself is range-safe (returns 0 outside coverage), so this
// only decides whether the SSD tail is even a candidate. It deliberately does not
// depend on handle state so a streaming handle can still use the SSD tail.
func shouldServeTailFromSSD(off, size, tailWarmupSize int64) bool {
	if size <= 0 || tailWarmupSize <= 0 {
		return false
	}
	return off >= warmup.TailStartFor(size, tailWarmupSize)
}

const resumeHeaderLimit = 2 * 1024 * 1024

// shouldRecordResumeOff reports whether a read may update the persisted resume position.
// PlaybackState is per-path, so before the single-primary invariant any handle touching the file
// could write here, and the monotonic guard it used to carry made the value a high-water mark
// that never came back down: a probe reading at 6431MB became the "resume position" for a player
// sitting at 1300MB, and the next session anchored the pump 5GB off (Lucky S01E04, 2026-08-22).
// Gating on the primary handle and dropping the monotonic guard records where the player
// actually is. The 2MB floor and the tail-probe ceiling still exclude header and Cues reads.
func shouldRecordResumeOff(healthy, isPrimary bool, off, size int64) bool {
	if !healthy || !isPrimary || size <= 0 {
		return false
	}
	return off > resumeHeaderLimit && off < size-tailProbeZoneSize(size)
}

// resumeAnchorFromPersisted applies the tail-probe guard to a persisted resume
// position. Returns (anchor, zeroed): anchor is a valid pump start (0 when unusable),
// zeroed=true when the value lies in the tail-probe zone (or beyond EOF) and must be
// cleared - a single scanner probe reading MKV Cues near the end of a file must never
// look like a real playback position. Shared by the registry seeding and the DB
// fallback so both paths apply identical semantics.
func resumeAnchorFromPersisted(lastSeekOff, size int64) (anchor int64, zeroed bool) {
	if lastSeekOff > resumeHeaderLimit && lastSeekOff < size-tailProbeZoneSize(size) {
		return lastSeekOff, false
	}
	if lastSeekOff >= size-tailProbeZoneSize(size) {
		return 0, true
	}
	return 0, false
}

// shouldInterruptPump keeps the pump running across a tail probe, including
// the return to the head during warmup.
func shouldInterruptPump(prevOff, off, budget int64, tailProbe bool) bool {
	if tailProbe {
		return false
	}
	return shouldInterruptForSeek(prevOff, off, budget)
}

// primaryActiveWindow is how recently a primary that has streamed must have read to count as a
// player that is watching: the configured warm_start_idle_seconds, the idle time after which
// the read path already treats a handle as starting afresh. A buffered player goes quiet for
// seconds between bursts; once it is quiet for longer nothing watches through its primary and
// it is up for taking, which is what a reopen or a seek through another handle needs.
func primaryActiveWindow() time.Duration {
	if cfg := gc(); cfg != nil && cfg.WarmStartIdleSeconds > 0 {
		return time.Duration(cfg.WarmStartIdleSeconds) * time.Second
	}
	return 6 * time.Second
}

// activeStreamingPrimary returns the primary handle on path, other than except, that has
// streamed like a player and read within primaryActiveWindow, or nil. A stale probe primary
// (header and Cues only) never streamed, so it never blocks the real player. It takes no lock:
// the read path calls it for every read of a non-primary handle.
func activeStreamingPrimary(path string, except *MkvHandle) *MkvHandle {
	var found *MkvHandle
	now := time.Now().UnixNano()
	app.activeHandles.Range(func(key, _ interface{}) bool {
		other, ok := key.(*MkvHandle)
		if !ok || other == except || other.path != path || !other.isPrimaryHandle.Load() || !other.streamedOnce.Load() {
			return true
		}
		if now-other.lastRead.Load() <= int64(primaryActiveWindow()) {
			found = other
			return false
		}
		return true
	})
	return found
}

// mayTakeOverStreamingPrimary reports whether h is the successor of inc, a primary that is
// watching: the player of the session, opened after inc and no later than the play webhook
// that started the session (sessionStart, set by media.play only; resume, pause and stop leave
// it alone). An analysis started during a session opens after that play; when the analysis ran
// first, the player opens after it and before the webhook.
//
// Anything else waits for inc to go quiet (activeStreamingPrimary is nil then) or to be
// released. A reopen that leaves the old handle open is served as a probe until then: a
// buffered player goes silent between bursts all the time, and a probe opening in such a lull
// must never be able to write the resume position.
func mayTakeOverStreamingPrimary(h, inc *MkvHandle, sessionStart time.Time) bool {
	return !h.openedAt.IsZero() && h.openedAt.After(inc.openedAt) && !h.openedAt.After(sessionStart)
}

// defersTo reports whether h must leave the primary to inc, a primary that is watching. An
// incumbent that opened after h wins this way only over a handle that was never primary: an
// older handle that was is the player returning (after a pause, say) and retakes the primary
// on the normal rules, a sequential proof or a seek.
func (h *MkvHandle) defersTo(inc *MkvHandle, sessionStart time.Time) bool {
	// Two distinct confirmed players can coexist. Neither needs to
	// displace an actively streaming owner to get independent coverage.
	if v, ok := app.playbackRegistry.Load(h.path); ok && v.(*PlaybackState).multipleViewers() {
		return true
	}
	if inc.openedAt.After(h.openedAt) {
		// The older handle is the player returning only if it was the primary before: a
		// probe that opened ahead of the player (a library scan) never was, and defers.
		return !h.wasPrimary.Load()
	}
	return !mayTakeOverStreamingPrimary(h, inc, sessionStart)
}

func (h *MkvHandle) sessionStart() time.Time {
	if val, ok := app.playbackRegistry.Load(h.path); ok {
		if ps, ok := val.(*PlaybackState); ok {
			return ps.sessionStartedAt()
		}
	}
	return time.Time{}
}

// shadowsActivePlayer reports whether h is a second handle on a file whose primary is watching
// and h is not the player's successor (a probe). Such a handle never takes the primary, never
// interrupts or moves the pump and never fills the shared read-ahead cache (which would evict
// the primary's next chunks, oldest first).
func (h *MkvHandle) shadowsActivePlayer() bool {
	if h.isPrimaryHandle.Load() {
		return false
	}
	inc := activeStreamingPrimary(h.path, h)
	if inc == nil {
		return false
	}
	return h.defersTo(inc, h.sessionStart())
}

// primaryProofFor returns how many consecutive sequential reads a challenger must show before it
// may take primary. One landing within the read-ahead budget of the incumbent is the player moving
// normally (its own reopen lands right where it left off) and needs the base proof. One landing
// further away would drag the pump across the file, so it must sustain the streak far longer than
// a short-lived probe can: Lucky S01E04, 2026-08-22 saw handles attach at 5578/6069/6430MB, earn
// primary within 2-3s and be released immediately, each yanking the pump away from a player
// reading 2GB behind. A genuine seek by an open handle promotes through Read()'s seek path
// instead, so it never pays this. The extended proof is also the escape hatch that stops a wrong
// incumbent from wedging primary forever.
func primaryProofFor(challengerOff, incumbentOff, budget int64) int32 {
	if incumbentOff <= 0 || budget <= 0 {
		return primaryProofReads // no incumbent to displace
	}
	d := challengerOff - incumbentOff
	if d < 0 {
		d = -d
	}
	if d <= budget {
		return primaryProofReads
	}
	return primaryProofReads * 4
}

// primaryOffsetFor returns the offset of the current primary handle on path, or 0 if there is none.
func primaryOffsetFor(path string, except *MkvHandle) int64 {
	var off int64
	app.activeHandles.Range(func(key, _ interface{}) bool {
		other, ok := key.(*MkvHandle)
		if ok && other != except && other.path == path && other.isPrimaryHandle.Load() {
			if o := other.followOff(); o > off {
				off = o
			}
		}
		return true
	})
	return off
}

// Why a handle was promoted, as the [V284] line names it. One per becomePrimary call site.
const (
	// promoteAttachFirstRef: the first reference on a pump that already runs (a reconnect after
	// every handle left), which inherits the player's position.
	promoteAttachFirstRef = "attach_first_ref"
	// promoteAttachFirstRefLate: the same, found only after the wait for a master slot, when
	// another handle had registered the pump meanwhile.
	promoteAttachFirstRefLate = "attach_first_ref_after_slot_wait"
	// promotePumpCreator: the handle that started the pump.
	promotePumpCreator = "pump_creator"
	// promoteSequentialReads: primaryProofFor consecutive sequential reads during a playback.
	promoteSequentialReads = "sequential_reads"
	// promoteSeekDuringPlayback: a genuine seek by a secondary handle during a playback.
	promoteSeekDuringPlayback = "seek_during_playback"
)

// becomePrimary makes h the only primary handle for its path, returning false if it already was.
// A real promotion logs one [V284] line: why (a promote* reason), whether another primary was
// displaced, the offset off the caller read or follows and the handle's sequential streak reads.
// The pump follows the MAX of the primary offsets, so a probe that earned primary and then went
// idle kept dragging it to a frozen offset (Soulm8te, 2026-08-22: a stale PRI@8697MB anchored the
// pump 7.8GB past a player reading at 1120MB). Demotion is edge-triggered here at promotion time,
// never recomputed per pump tick: re-evaluating relevance every tick is what made the freshness
// heuristic in 6ae20c9 thrash (6517 jump pairs in 19h). Demoted handles lose their sequential
// streak too, so reclaiming primary costs a fresh primaryProofReads run and a frozen handle,
// which by definition stops reading, can never reclaim it at all.
func becomePrimary(h *MkvHandle, reason string, off int64, reads int32) bool {
	if !h.isPrimaryHandle.CompareAndSwap(false, true) {
		return false
	}
	hadPrimary := false
	app.activeHandles.Range(func(key, _ interface{}) bool {
		other, ok := key.(*MkvHandle)
		if ok && other != h && other.path == h.path && other.isPrimaryHandle.CompareAndSwap(true, false) {
			other.seqAdvances.Store(0)
			if repair := pumpStateFor(h.path).repairFor(other); repair != nil {
				repair.cancel()
			}
			hadPrimary = true
		}
		return true
	})
	logger.Info(fmt.Sprintf("[V284] Handle promoted to primary: reason=%s had_primary=%t off=%dMB reads=%d", reason, hadPrimary, max(off, 0)/(1024*1024), reads), "file", filepath.Base(h.path))
	return true
}

// Allow a healthy pump its full share of lead plus the same seek gap as
// a forward jump. More RAM can grow the lead without masking a rewind.
// A zero player offset during handoff must never drag the pump back to 0.
func pumpStrandedAhead(offset, playerOff, share int64) bool {
	if playerOff <= 0 || share <= 0 || offset <= playerOff {
		return false
	}
	return offset-playerOff-share > min(share, maxSeekGap)
}

// shouldFireStarvationRevival decides whether the pump loop must self-revive: the
// pump is confirmed playback, its lead over the player is thin (< 16MB), and it is
// advancing below 75% of the player's consumption rate for the observation window.
// This replicates what a manual player seek does via V286b (Interrupt + ResetShield +
// fresh peer selection) without moving the player. Rates are bytes/second averaged
// over the 10s window by the caller. The lead gate protects the healthy hard-limit
// idle (lead = ReadAheadBudget): a pump with a thick lead is deliberately stopped,
// not starved (coincidentally the same 16MB as warmup.TailWarmupSize, but a
// different purpose: the watchdog lead, not the SSD tail coverage). Cooldown
// prevents revival storms.
func shouldFireStarvationRevival(confirmed bool, leadBytes int64, pumpRate, playerRate float64, cooldownAge time.Duration) bool {
	if !confirmed || cooldownAge < 60*time.Second {
		return false
	}
	if playerRate <= 0 || leadBytes >= 16*1024*1024 {
		return false
	}
	return pumpRate < playerRate*0.75
}

func (h *MkvHandle) seedPumpResume(hash string, ps *PlaybackState, useDB bool) {
	var observed int64
	if ps != nil {
		ps.mu.RLock()
		observed = ps.LastSeekOff
		ps.mu.RUnlock()
	}
	if observed > resumeHeaderLimit {
		seeded, stale := h.seedResume(hash, ps, observed, observed, useDB)
		if seeded || stale {
			return
		}
		observed = 0 // a tail probe was cleared, but SQLite may still hold a valid position
	}
	// A clean stop leaves the saved position only in SQLite. Keep the
	// same owner through the lookup, including a genuinely absent entry.
	if !useDB || stateDB == nil || !h.resumeOwnerCurrent(hash, ps) {
		return
	}
	if rec, err := stateDB.LoadPlaybackStateByPath(h.path); err == nil && rec != nil && rec.Hash == hash && rec.LastSeekOff > 0 {
		if seeded, _ := h.seedResume(hash, ps, observed, rec.LastSeekOff, true); seeded {
			logger.Info(fmt.Sprintf("[ResumeAnchor] Seeded pump start from DB: %.1fMB", float64(rec.LastSeekOff)/(1<<20)))
		}
	}
}

// A torrent hash alone cannot distinguish files within the same pack.
func (h *MkvHandle) resumeOwnerCurrent(hash string, ps *PlaybackState) bool {
	raw, _ := app.playbackRegistry.Load(h.path)
	current, _ := raw.(*PlaybackState)
	return current == ps && (ps == nil || ps.Hash == hash && !ps.removed.Load()) && !h.ram.Stale()
}

func (h *MkvHandle) seedResumeAnchor(ps *PlaybackState, lastSeekOff int64) bool {
	seeded, _ := h.seedResume(h.hash, ps, lastSeekOff, lastSeekOff, true)
	return seeded
}

// observed pins the in-memory position even when lastSeekOff came
// from SQLite. A stale snapshot must never trigger another lookup.
func (h *MkvHandle) seedResume(hash string, ps *PlaybackState, observed, lastSeekOff int64, useDB bool) (seeded, stale bool) {
	if lastSeekOff <= resumeHeaderLimit {
		return false, false
	}
	anchor, zeroed := resumeAnchorFromPersisted(lastSeekOff, h.size)
	if anchor > 0 {
		if !h.publishResumeSeed(hash, ps, observed, anchor) {
			return false, true
		}
		logger.Info(fmt.Sprintf("[ResumeAnchor] Seeding pump start from persisted resume position: %.1fMB", float64(anchor)/(1<<20)))
		return true, false
	}
	repairDB := zeroed && useDB && stateDB != nil && hash != ""
	if repairDB {
		// Match the save order. Recheck the position only after any
		// earlier snapshot has reached SQLite, with no reader lock held.
		mu := playbackWriteLock(h.path)
		mu.Lock()
		defer mu.Unlock()
	}
	if ps != nil {
		ps.mu.Lock()
	}
	stale = !h.resumeOwnerCurrent(hash, ps) || ps != nil && ps.LastSeekOff != observed
	if ps != nil {
		if !stale && zeroed && observed == lastSeekOff {
			ps.LastSeekOff = 0
		}
		ps.mu.Unlock()
	}
	if stale {
		return false, true
	}
	if repairDB {
		if cleared, err := stateDB.ClearPlaybackSeekOff(h.path, hash, lastSeekOff); err != nil {
			logger.Info(fmt.Sprintf("[ResumeAnchor] Failed to zero poisoned last_seek_off for %s: %v", filepath.Base(h.path), err), "file", filepath.Base(h.path), "err", err)
		} else if cleared {
			logger.Info(fmt.Sprintf("[ResumeAnchor] Zeroed poisoned last_seek_off (%.1fMB in tail zone) for %s", float64(lastSeekOff)/(1<<20), filepath.Base(h.path)), "file", filepath.Base(h.path))
		}
	}
	return false, false
}

// Publish the seed and arm its correction together with respect to Read.
func (h *MkvHandle) publishResumeSeed(hash string, ps *PlaybackState, observed, anchor int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ps != nil {
		// Another primary can advance the shared position without
		// touching this handle. Match Read's handle -> playback order.
		ps.mu.RLock()
		defer ps.mu.RUnlock()
		if ps.LastSeekOff != observed {
			return false
		}
	}
	if !h.resumeOwnerCurrent(hash, ps) || !atomic.CompareAndSwapInt64(&h.lastOff, -1, anchor) {
		return false
	}
	if h.pumpState != nil {
		h.pumpState.resumeTarget.Store(-anchor)
	}
	return true
}

// forceTorrentWarmupActive marks hash/fileID as warmup-active unconditionally. Used at Open() for
// genuine cold starts (!headReady), before any WriteChunk has happened yet (and thus before
// DiskWarmup's writeWorker has had a chance to record the STARTING state itself), so aggressive
// PEX churn (Task 3) and the hedge watchdog (Task 4) catch the torrent's initial peer-connection
// burst instead of missing it. warmup.OnWarmupStateChange (wired in main() at startup) owns
// turning this back to false once the writeWorker actually observes STARTING/COMPLETED -
// synchronously, from inside processWrite itself, not by polling IsWarmingUp() from here (which
// would race ahead of the async write queue - WriteChunk only enqueues and returns immediately).
func forceTorrentWarmupActive(hash string, fileID int) {
	if warmup.DiskWarmup == nil {
		return
	}
	if tr := torr.PeekTorrent(hash); tr != nil && tr.Torrent != nil {
		tr.Torrent.SetWarmupActive(true, fileID)
	}
}
