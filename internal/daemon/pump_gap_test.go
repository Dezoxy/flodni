package daemon

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/readahead"
)

const gapStart = 128 * mb

func gapPump(t *testing.T) (*fakeEngine, *MkvHandle, *NativePumpState) {
	t.Helper()
	fe := useEngineReadPath(t)
	h, ps := pumpHandle("/m/x.mkv", gb)
	h.pumpState = ps
	h.state.Store(stateStreaming)
	h.lastOff, h.lastLen = gapStart+mb, 128<<10
	h.requestEnd = h.lastOff + int64(h.lastLen)
	h.lastRead.Store(time.Now().UnixNano())
	h.isPrimaryHandle.Store(true)
	h.streamedOnce.Store(true)
	h.seqRun.Store(primaryProofReads)
	takeSlot(h)
	app.activeHandles.Store(h, true)
	app.activePumps.Store(h.path, ps)
	app.playbackRegistry.Store(h.path, &PlaybackState{IsHealthy: true, Hash: h.hash})
	old, oldBounded := sessionFilePieces, pumpGapFilePieces
	pumpGapFilePieces = func(hash string, file int, from, limit int64, maxPieces int) *native.FilePieceMap {
		if maxPieces <= 0 || maxPieces > 16384 {
			t.Errorf("unexpected repair bitmap bound %d", maxPieces)
		}
		return sessionFilePieces(hash, file, from, limit)
	}
	sessionFilePieces = func(hash string, file int, from, limit int64) *native.FilePieceMap {
		// At +1 MiB the 26 MiB margin admits starts through +24 MiB.
		const piece = 4 * mb
		if hash != h.hash || file != h.fileID || from < 0 || limit <= from || limit-from/piece*piece > 28*mb || limit > h.size {
			t.Errorf("unexpected piece lookup %d..%d", from, limit)
			return nil
		}
		return &native.FilePieceMap{PieceLen: piece, First: int(from / piece), Complete: make([]bool, (limit-1)/piece-from/piece+1)}
	}
	t.Cleanup(func() {
		app.activePumps.Delete(h.path)
		sessionFilePieces, pumpGapFilePieces = old, oldBounded
	})
	return fe, h, ps
}

func gapShare(h *MkvHandle, chunk int64) int64 {
	return currentPumpBudget(h.path).share(gc().ReadAheadBudget, chunk)
}

// A player without a pump held half of the 64 MiB budget at the start
// of the iteration. Even if it has since left, the third chunk remains
// beyond the sampled must-serve margin until the next iteration.
func TestPumpGapUsesLoopShare(t *testing.T) {
	fe, h, ps := gapPump(t)
	const chunk = 8 * mb
	cfg := *gc()
	cfg.ReadAheadBase = chunk
	globalConfig.Store(&cfg)
	sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
		return &native.FilePieceMap{PieceLen: chunk, First: int(gapStart / chunk), Complete: []bool{true, true, false}}
	}
	prior := pumpBudget{playing: 1, streams: 1, reserved: 32 * mb}
	var g pumpGap
	const cursor = gapStart + 4*chunk
	attempts, published := pumpRepairAttempts.Load(), pumpRepairPublications.Load()
	if g.repair(t.Context(), h, ps, cursor, chunk, h.lastOff, prior.share(cfg.ReadAheadBudget, chunk)) {
		t.Fatal("ignored the loop's reserved RAM")
	}
	engineQuiet(t, fe)
	g.next = time.Time{}
	if !g.repair(t.Context(), h, ps, cursor, chunk, h.lastOff, gapShare(h, chunk)) || !raCache.Exists(h.path, gapStart+2*chunk) {
		t.Fatal("fresh share did not allow the repair")
	}
	if pumpRepairAttempts.Load() != attempts+1 || pumpRepairPublications.Load() != published+1 {
		t.Fatal("only the admitted, published repair should count")
	}
}

func TestPumpRepairsFirstGapBeforeForwardFill(t *testing.T) {
	fe, h, ps := gapPump(t)
	// The consumed prefix is missing, but the rest of the current chunk
	// is in RAM. The next chunk is verified, the third only partially cached.
	raCache.Put(h.path, h.requestEnd, gapStart+4*mb-1, make([]byte, gapStart+4*mb-h.requestEnd))
	raCache.Put(h.path, gapStart+8*mb, gapStart+9*mb-1, make([]byte, mb))
	sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
		return &native.FilePieceMap{PieceLen: 4 * mb, First: int(gapStart / (4 * mb)), Complete: []bool{false, true, false}}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const cursor = gapStart + 32*mb
	r := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
		cancel()
		if off != cursor || ps.pumpOff.Load() != cursor || !raCache.Covered(h.path, gapStart+8*mb, gapStart+12*mb-1) {
			t.Error("forward fill ran before repair or changed cursor")
		}
		return len(p), nil
	}}
	h.nativePump(ctx, r, cursor, ps)
	if got := fe.blockCalls(); len(got) != 1 || got[0] != (blockCall{h.hash, h.fileID, gapStart + 8*mb, int(4 * mb)}) {
		t.Fatalf("repair calls = %+v", got)
	}
}

func TestPredictivePrefetchChecksWholeNextChunk(t *testing.T) {
	for _, hit := range []bool{true, false} {
		t.Run(fmt.Sprintf("hit=%t", hit), func(t *testing.T) {
			fe := useEngineReadPath(t)
			h := engineHandle("/test/partial.mkv", gb)
			h.state.Store(stateStreaming)
			const off = gapStart - 256*1024
			atomic.StoreInt64(&h.lastOff, off-256*1024)
			if hit {
				raCache.Put(h.path, off, gapStart-1, make([]byte, 256*1024))
			}
			raCache.Put(h.path, gapStart, gapStart+7, make([]byte, 8))
			raCache.Put(h.path, gapStart+40*mb, gapStart+40*mb+7, make([]byte, 8))
			readBytes(t, h, 256*1024, off)
			waitUntil(t, "predictive fetch", flightFree(h.path, gapStart))
			if got := fe.blockCalls(); len(got) != 1 || got[0].off != gapStart || !raCache.Covered(h.path, gapStart, gapStart+4*mb-1) {
				t.Fatalf("missing predictive fill: %+v", got)
			}
		})
	}
}

func TestPumpGapSkipsUnsafeOrUnnecessaryWork(t *testing.T) {
	for _, name := range []string{"unknown", "truncated", "complete", "idle", "probe", "released", "cold", "warmup", "unconfirmed", "queued seek", "owner", "demand", "prefetch", "busy", "forward", "refused", "tail window", "last slot", "margin"} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			key := fmt.Sprintf("%s:%d", h.path, gapStart)
			cursor := gapStart + 32*mb
			switch name {
			case "unknown":
				sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap { return nil }
			case "truncated", "complete":
				sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
					n := 3
					if name == "truncated" {
						n = 1
					}
					return &native.FilePieceMap{PieceLen: 4 * mb, First: int(gapStart / (4 * mb)), Complete: []bool{true, true, true}[:n]}
				}
			case "idle":
				h.lastRead.Store(time.Now().Add(-time.Minute).UnixNano())
			case "probe":
				h.tailHold.Store(h.lastOff)
			case "released":
				h.released.Store(true)
			case "cold":
				h.cold = &coldScan{}
			case "warmup":
				h.state.Store(stateWarmup)
			case "unconfirmed":
				app.playbackRegistry.Delete(h.path)
			case "queued seek":
				ps.resumeTarget.Store(500 * mb)
			case "owner":
				h.pumpState = &NativePumpState{}
			case "demand":
				app.inFlightFetches.Store(key, &fetchFlight{})
			case "prefetch":
				app.inFlightPrefetches.Store(key, true)
				defer app.inFlightPrefetches.Delete(key)
			case "busy":
				for len(masterDataSemaphore) < cap(masterDataSemaphore) {
					masterDataSemaphore <- struct{}{}
				}
			case "tail window":
				useDiskWarmup(t)
				h.usesWarmup = true
				h.size = gapStart + 8*mb
			case "last slot":
				for len(masterDataSemaphore) < cap(masterDataSemaphore)-1 {
					masterDataSemaphore <- struct{}{}
				}
			case "margin":
				cfg := *gc()
				cfg.FillPaceMarginMB = 1
				globalConfig.Store(&cfg)
				raCache.Put(h.path, gapStart, gapStart+4*mb-1, make([]byte, 4*mb))
				raCache.Put(h.path, gapStart+4*mb, gapStart+8*mb-1, make([]byte, 4*mb))
			case "forward":
				cursor = gapStart
			case "refused":
				s, _ := refuseEnv(t, wireMargin)
				s.unconfirmedSwarm.Store(wireMargin)
				app.playbackRegistry.Store(h.path, &PlaybackState{ReadCount: 3, LastSeekOff: h.lastOff, LastReadAt: time.Now()})
				if !h.playbackIsLive() || !budgetBlocksFetch(h.path, gapStart, 4*mb, h.size) {
					t.Fatal("expected blocked inferred playback")
				}
			}
			var g pumpGap
			g.repair(t.Context(), h, ps, cursor, 4*mb, h.lastOff, gapShare(h, 4*mb))
			engineQuiet(t, fe)
		})
	}
}

func TestPumpGapDiscardsStaleOrPartialAndBoundsRepeats(t *testing.T) {
	for _, name := range []string{"short", "error", "seek", "release", "replaced", "hash", "invalidated", "newer", "demand", "evicted", "deadline", "cancel"} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			key := fmt.Sprintf("%s:%d", h.path, gapStart)
			raCache.Put(h.path, gapStart, gapStart, []byte{7})
			calls := 0
			fe.blockContextFn = func(fetch context.Context, _ string, _ int, off int64, p []byte) (int, error) {
				calls++
				if _, ok := fetch.Deadline(); !ok || off != gapStart {
					t.Fatal("unbounded or wrong target")
				}
				switch name {
				case "short":
					return len(p) - 1, nil
				case "error":
					return len(p), context.Canceled
				case "seek":
					atomic.StoreInt64(&h.lastOff, 500*mb)
				case "release":
					h.released.Store(true)
				case "replaced":
					app.activePumps.Store(h.path, &NativePumpState{})
				case "hash":
					h.hash = "other"
				case "invalidated":
					raCache.Drop(h.path, gapStart, gapStart+mb)
				case "newer":
					raCache.Put(h.path, gapStart, gapStart, []byte{9})
				case "demand":
					app.inFlightFetches.Store(key, &fetchFlight{})
				case "deadline":
					<-fetch.Done()
				case "cancel":
					cancel()
					<-fetch.Done()
				}
				return len(p), nil
			}
			before := fetchMetrics.discarded[loanPrefetch].Load()
			attempts, published := pumpRepairAttempts.Load(), pumpRepairPublications.Load()
			var g pumpGap
			g.repair(ctx, h, ps, gapStart+32*mb, 4*mb, h.lastOff, gapShare(h, 4*mb))
			if name == "evicted" {
				if !raCache.Covered(h.path, gapStart, gapStart+4*mb-1) {
					t.Fatal("repair did not land")
				}
				raCache.Drop(h.path, gapStart, gapStart+1)
			}
			g.next = time.Time{}
			g.repair(ctx, h, ps, gapStart+32*mb, 4*mb, h.lastOff, gapShare(h, 4*mb))
			if pumpRepairAttempts.Load() != attempts+1 || pumpRepairPublications.Load() != published+int64(boolToInt(name == "evicted")) {
				t.Fatal("counted a skipped attempt or an unpublished fill")
			}
			wantDiscard := int64(1)
			if name == "error" || name == "evicted" {
				wantDiscard = 0
			}
			if got := fetchMetrics.discarded[loanPrefetch].Load() - before; got != wantDiscard {
				t.Errorf("discarded fills = %d, want %d", got, wantDiscard)
			}
			if calls != 1 || !flightFree(h.path, gapStart)() || len(masterDataSemaphore) != 1 {
				t.Fatalf("calls=%d or leaked flight/slot", calls)
			}
			got := raCache.Get(h.path, gapStart, gapStart)
			switch name {
			case "invalidated", "evicted":
				if got != nil {
					t.Error("resurrected discarded bytes")
				}
			case "newer":
				if len(got) != 1 || got[0] != 9 {
					t.Error("overwrote a newer fill")
				}
			default:
				if len(got) != 1 || got[0] != 7 {
					t.Error("overwrote a partial chunk")
				}
			}
		})
	}
}

func TestPumpGapClampsAtEOFWithAnAttachedPlayer(t *testing.T) {
	fe, owner, ps := gapPump(t)
	owner.size = math.MaxInt64
	const chunk = 4 * mb
	const base = math.MaxInt64 / chunk * chunk
	owner.lastOff, owner.requestEnd = base+mb, base+mb+1024
	creator := engineHandle(owner.path, owner.size)
	creator.released.Store(true)
	var g pumpGap
	g.repair(t.Context(), creator, ps, owner.size, chunk, owner.lastOff, gapShare(creator, chunk))
	if calls := fe.blockCalls(); len(calls) != 1 || calls[0].off != base || int64(calls[0].n) != owner.size-base {
		t.Fatalf("wrong last chunk: %+v", calls)
	}
}

func TestPumpGapParkedSlowRefill(t *testing.T) {
	fe, h, ps := gapPump(t)
	raCache.Put(h.path, h.requestEnd, gapStart+4*mb-1, make([]byte, gapStart+4*mb-h.requestEnd))
	const cursor = gapStart + 56*mb
	synctest.Test(t, func(t *testing.T) {
		h.lastRead.Store(time.Now().UnixNano())
		h.lastActivityTime = time.Now()
		app.playbackRegistry.Store(h.path, &PlaybackState{ReadCount: 3, LastSeekOff: h.lastOff, LastReadAt: time.Now()})
		fe.blockContextFn = func(fetch context.Context, _ string, _ int, off int64, p []byte) (int, error) {
			if off != gapStart+4*mb || ps.pumpOff.Load() != cursor {
				t.Fatal("wrong gap or cursor")
			}
			time.Sleep(1500 * time.Millisecond)
			if fetch.Err() != nil {
				t.Fatal("repair expired before the transfer finished")
			}
			return len(p), nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 1600*time.Millisecond)
		defer cancel()
		r := &fakeReader{}
		h.nativePump(ctx, r, cursor, ps)
		if len(r.readCalls()) != 0 || !raCache.Covered(h.path, gapStart+4*mb, gapStart+8*mb-1) {
			t.Fatal("parked pump did not repair")
		}
	})
}

func TestPumpGapTimeoutLeavesDemandAndForwardFillFree(t *testing.T) {
	fe, h, ps := gapPump(t)
	// The first half-chunk is verified but absent from RAM. A sequential
	// request before the gap needs the same chunk without canceling repair.
	const cursor = gapStart + 32*mb
	h.lastOff = gapStart + 256*1024
	h.requestEnd = h.lastOff + int64(h.lastLen)
	demand := h.requestEnd
	sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
		return &native.FilePieceMap{PieceLen: 2 * mb, First: int(gapStart / (2 * mb)), Complete: []bool{true, false, false, false, false, false}}
	}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		h.lastRead.Store(started.UnixNano())
		h.lastActivityTime = started
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		fe.aheadFn = func(_ int, off int64, buf, dest []byte, fill func(int, bool, error)) (int, error) {
			if _, ok := app.inFlightFetches.Load(fmt.Sprintf("%s:%d", h.path, gapStart)); !ok || off != demand || flightFree(h.path, gapStart)() {
				t.Fatal("demand did not lead its own flight during repair")
			}
			buf[0], dest[0] = 7, 7
			fill(len(dest), true, nil)
			return len(dest), nil
		}
		fe.blockContextFn = func(fetch context.Context, _ string, _ int, off int64, p []byte) (int, error) {
			if off != gapStart || readBytes(t, h, 128<<10, demand)[0] != 7 || time.Since(started) != 0 || fetch.Err() != nil {
				t.Fatal("same-chunk demand waited on or canceled repair")
			}
			<-fetch.Done()
			if fetch.Err() != context.DeadlineExceeded || time.Since(started) != 4*time.Second {
				t.Fatal("expected a four-second repair timeout")
			}
			return len(p), nil // late success must not overwrite the demand
		}
		r := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
			if off != cursor || len(masterDataSemaphore) != 1 || ps.gapRead.Load() != nil || !flightFree(h.path, gapStart)() {
				t.Fatal("repair held capacity or moved the forward reader")
			}
			cancel()
			return len(p), nil
		}}
		h.nativePump(ctx, r, cursor, ps)
		got := raCache.Get(h.path, demand, demand)
		if len(got) != 1 || got[0] != 7 || raCache.Covered(h.path, gapStart+2*mb, gapStart+2*mb) ||
			!raCache.Covered(h.path, cursor, cursor+4*mb-1) || len(masterDataSemaphore) != 0 {
			t.Fatal("lost demand, published stale bytes, missed forward fill or leaked capacity")
		}
	})
}

func TestSpeculativeContendersLeaveDemandCapacity(t *testing.T) {
	useEngineReadPath(t)
	if !trySpeculativeSlot() {
		t.Fatal("empty pool refused a speculative read")
	}
	// Keep every successful admission until all contenders have finished.
	var wg sync.WaitGroup
	var granted atomic.Int32
	start := make(chan struct{})
	for range 2 * cap(masterDataSemaphore) {
		wg.Go(func() {
			<-start
			if trySpeculativeSlot() {
				granted.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	held := 1 + int(granted.Load())
	if len(masterDataSemaphore) != held {
		t.Fatal("speculative admission leaked a slot")
	}
	select {
	case masterDataSemaphore <- struct{}{}:
		<-masterDataSemaphore
	default:
		t.Fatal("speculative holders starved demand")
	}
	for range held {
		<-masterDataSemaphore
	}
}

func TestPredictiveShortReadCooldownAndProgress(t *testing.T) {
	fe, h, _ := gapPump(t)
	raCache.Put(h.path, gapStart+4*mb, gapStart+4*mb, []byte{7})
	fe.blockFn = func(_ int, _ int64, p []byte) (int, error) { return len(p) - 1, nil }
	for range 3 {
		h.predictChunk(gapStart+4*mb, 4*mb, false)
		waitUntil(t, "predictions", flightFree(h.path, gapStart+4*mb))
	}
	h.lastOff += 4 * mb
	h.predictChunk(gapStart+8*mb, 4*mb, false)
	waitUntil(t, "next prediction", flightFree(h.path, gapStart+8*mb))
	if calls := fe.blockCalls(); len(calls) != 2 || calls[1].off != gapStart+8*mb {
		t.Fatalf("calls=%+v", calls)
	}
	if got := raCache.Get(h.path, gapStart+4*mb, gapStart+4*mb); len(got) != 1 || got[0] != 7 {
		t.Error("short prefetch published")
	}
}

func TestPumpGapCanceledWhenOwnerLeaves(t *testing.T) {
	for _, name := range []string{"seek", "release"} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			fe.blockContextFn = func(fetch context.Context, _ string, _ int, _ int64, p []byte) (int, error) {
				if name == "release" {
					if errno := h.Release(t.Context()); errno != 0 {
						t.Fatal(errno)
					}
					stopTimer(&app.priorityTimers, h.path)
				} else {
					raCache.Put(h.path, 2*gapStart, 2*gapStart+4095, make([]byte, 4096))
					readBytes(t, h, 4096, 2*gapStart)
				}
				if fetch.Err() != context.Canceled {
					t.Error("stale repair still running")
				}
				return len(p), nil
			}
			var g pumpGap
			if !g.repair(t.Context(), h, ps, gapStart+32*mb, 4*mb, h.lastOff, gapShare(h, 4*mb)) || raCache.Exists(h.path, gapStart) {
				t.Error("missing attempt or stale publication")
			}
		})
	}
}

func TestPredictivePrefetchUnlinkedHandleAndNoTokens(t *testing.T) {
	fe, h, _ := gapPump(t)
	h.openID = 1
	fe.blockFn = func(_ int, _ int64, p []byte) (int, error) {
		// An unlink unregisters handles even if Release has not run yet.
		app.activeHandles.Delete(h)
		return len(p), nil
	}
	h.predictChunk(gapStart+4*mb, 4*mb, false)
	waitUntil(t, "unlinked prediction", flightFree(h.path, gapStart+4*mb))
	if raCache.Exists(h.path, gapStart+4*mb) {
		t.Error("unlinked handle published")
	}
	app.activeHandles.Store(h, true)
	for globalRateLimiter.TryAcquire() {
	}
	h.lastOff += 4 * mb
	h.predictChunk(gapStart+8*mb, 4*mb, true)
	if !flightFree(h.path, gapStart+8*mb)() || len(masterDataSemaphore) != 1 || len(fe.blockCalls()) != 1 {
		t.Error("a rate-limited prediction must skip immediately")
	}
}

// Budget is read after copying the speculative bytes and before taking the
// shard lock. Retire the path exactly there, after both owner checks passed.
func TestSpeculativeFillCannotSurvivePathReplacement(t *testing.T) {
	for _, name := range []string{"unlink", "library", "repair", "cancel"} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/partial=%t", name, partial), func(t *testing.T) {
				useEngineReadPath(t)
				withDirCache(t)
				const path = "/test/movie.mkv"
				const other = "/test/sibling.mkv"
				const chunk = 1024
				var beforeCommit func()
				raCache = readahead.New(readahead.Config{
					Base: func() int64 { return chunk },
					Budget: func() int64 {
						if f := beforeCommit; f != nil {
							beforeCommit = nil
							f()
						}
						return 8 * chunk
					},
				})
				h := engineHandle(path, 4*chunk)
				h.openID = 1
				app.activeHandles.Store(h, true)
				raCache.Put(other, 0, 0, []byte{2})
				raCache.Put(path, 0, 0, []byte{3})
				raCache.Put(path, 2*chunk, 2*chunk, []byte{8})
				if partial {
					raCache.Put(path, chunk, chunk, []byte{4})
				}
				r, ok := h.reserveChunk(chunk, chunk, false)
				if !ok {
					t.Fatal("missing reservation")
				}
				defer r.release()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				beforeCommit = func() {
					switch name {
					case "cancel":
						cancel()
						return
					case "unlink":
						forceCloseVirtualFile(path)
					case "library":
						invalidateSyncRemovedPath(path)
					case "repair":
						app.activeHandles.Delete(h) // repair requires the old file to be closed
						newFileActionHooks(nil).Invalidate(path)
					}
					if _, ok := app.activeHandles.Load(h); ok {
						t.Fatal("old handle still registered")
					}
					raCache.Put(path, 0, 0, []byte{5}) // replacement demand
				}
				if r.fetch(ctx, func() bool { return true }) || beforeCommit != nil {
					t.Fatal("late speculative fill committed")
				}
				if name == "cancel" {
					if raCache.Exists(path, chunk) != partial || !raCache.Exists(path, 2*chunk) {
						t.Fatal("cancellation invalidated existing data")
					}
					return
				}
				if raCache.Exists(path, chunk) || raCache.Exists(path, 2*chunk) {
					t.Fatal("late speculative bytes survived path replacement")
				}
				for key, want := range map[string]byte{path: 5, other: 2} {
					if b := raCache.Get(key, 0, 0); len(b) != 1 || b[0] != want {
						t.Fatal("lost unrelated or replacement data")
					}
				}
			})
		}
	}
}

func TestSpeculativeFillNormalReopen(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			node, _ := useColdScan(t, false, 2)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			h := engineHandle(node.vMeta.Path, node.vMeta.Size)
			if !changed {
				h.fileID = 2
			}
			h.openID = 1
			app.activeHandles.Store(h, true)
			tailFillTargets.Store(h.path, tailFillTarget{h.hash, h.fileID, h.size})
			raCache.Put(h.path, 0, 0, []byte{7})
			r, ok := h.reserveChunk(4*mb, 4*mb, false)
			if !ok {
				t.Fatal("missing reservation")
			}
			defer r.release()
			reopened := openColdScan(t, node)
			if reopened.fileID != 2 || reopened.hash != h.hash {
				t.Fatalf("unexpected reopen target %d", reopened.fileID)
			}
			if r.current() == changed || raCache.Exists(h.path, 0) == changed || r.fill.Publish(t.Context(), make([]byte, 4*mb)) == changed {
				t.Fatal("wrong owner or cache after reopen")
			}
		})
	}
}

func TestPredictiveColdPlaybackNeedsResolutionAndProof(t *testing.T) {
	fe, h, _ := gapPump(t)
	h.cold = &coldScan{}
	const target = gapStart + 4*mb
	predict := func(afterMiss bool) {
		h.predictChunk(target, 4*mb, afterMiss)
		waitUntil(t, "cold prediction", flightFree(h.path, target))
	}
	predict(false)
	predict(true)
	h.cold.resolved.Store(true)
	app.playbackRegistry.Delete(h.path)
	predict(false)
	predict(true)
	engineQuiet(t, fe)
	app.playbackRegistry.Store(h.path, &PlaybackState{IsHealthy: true})
	predict(false)
	if len(fe.blockCalls()) != 1 || !raCache.Covered(h.path, target, target+4*mb-1) {
		t.Fatal("confirmed cold player missed prediction")
	}
}

func TestPredictiveAlternatingCooldown(t *testing.T) {
	fe, h, _ := gapPump(t)
	fe.blockFn = func(_ int, _ int64, p []byte) (int, error) { return len(p) - 1, nil }
	synctest.Test(t, func(t *testing.T) {
		const a, b = gapStart + 4*mb, gapStart + 8*mb
		predict := func(target int64) {
			atomic.StoreInt64(&h.lastOff, target-mb)
			h.predictChunk(target, 4*mb, false)
			synctest.Wait()
		}
		predict(a)
		predict(b)
		time.Sleep(2*time.Second - time.Nanosecond)
		predict(a)
		if len(fe.blockCalls()) != 2 {
			t.Fatal("alternating offsets evaded cooldown")
		}
		time.Sleep(time.Nanosecond)
		predict(a)
		if len(fe.blockCalls()) != 3 {
			t.Fatal("cooldown did not expire")
		}
	})
}

func TestPumpGapAttachedSuccessor(t *testing.T) {
	for _, kind := range []string{"seek", "promotion", "probe"} {
		t.Run(kind, func(t *testing.T) {
			fe, owner, ps := gapPump(t)
			ps.reader = &fakeReader{}
			const cursor = gapStart + 32*mb
			ps.pumpOff.Store(cursor)
			now := time.Now()
			owner.openedAt = now.Add(-time.Minute)
			next, _ := pumpHandle(owner.path, owner.size)
			next.openedAt = now.Add(-time.Second)
			next.lastOff = owner.lastOff
			next.state.Store(stateStreaming)
			if kind == "probe" {
				next.openedAt = now.Add(time.Second)
			}
			app.playbackRegistry.Store(owner.path, &PlaybackState{IsHealthy: true, SessionStart: now})
			if !next.attachToExistingPump(ps) {
				t.Fatal("attach failed")
			}
			defer next.uncountOpen()
			app.activeHandles.Store(next, true)
			const landed = 2 * gapStart
			raCache.Put(owner.path, landed, landed+4095, make([]byte, 4096))
			key := fmt.Sprintf("%s:%d", owner.path, landed)
			app.inFlightPrefetches.Store(key, true) // suppress unrelated warm landing
			defer app.inFlightPrefetches.Delete(key)
			fe.blockContextFn = func(ctx context.Context, _ string, _ int, _ int64, p []byte) (int, error) {
				if kind == "promotion" {
					becomePrimary(next, promoteSequentialReads, next.lastOff, primaryProofReads)
				} else {
					readBytes(t, next, 4096, landed)
				}
				if kind == "probe" {
					if ctx.Err() != nil || next.isPrimaryHandle.Load() {
						t.Fatal("probe disturbed repair")
					}
				} else if ctx.Err() != context.Canceled || !next.isPrimaryHandle.Load() {
					t.Fatal("successor failed to cancel repair immediately")
				}
				return len(p), nil
			}
			var g pumpGap
			if !g.repair(t.Context(), owner, ps, cursor, 4*mb, owner.lastOff, gapShare(owner, 4*mb)) || ps.pumpOff.Load() != cursor || raCache.Exists(owner.path, gapStart) != (kind == "probe") {
				t.Fatal("wrong repair publication or forward cursor")
			}
		})
	}
}

// An ordinary sequential reader can cross the warmup window without a
// webhook, an inferred playback or a pump. Only a streaming miss in the
// final quarter may predict an absent next chunk for such a reader.
func TestPredictiveUnconfirmedAfterMiss(t *testing.T) {
	for _, kind := range []string{"miss", "hit", "boundary", "partial", "probe", "one-byte tail"} {
		t.Run(kind, func(t *testing.T) {
			fe := useEngineReadPath(t)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			h := engineHandle("/test/sequential.mkv", gb)
			h.hasSlot.Store(false)
			h.state.Store(stateStreaming)
			h.openID = 1
			app.activeHandles.Store(h, true)
			app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: h.hash, ReadCount: 3})
			const start = 128 * mb
			const step = 256 << 10
			off := int64(start - step)
			switch kind {
			case "hit":
				raCache.Put(h.path, off, start-1, make([]byte, step))
			case "boundary":
				off = start - mb
			case "one-byte tail":
				h.size = start + 1
			case "partial":
				raCache.Put(h.path, start, start, []byte{7})
			case "probe":
				owner := engineHandle(h.path, h.size)
				owner.isPrimaryHandle.Store(true)
				owner.streamedOnce.Store(true)
				owner.lastRead.Store(time.Now().UnixNano())
				app.activeHandles.Store(owner, true)
			}
			h.lastOff, h.lastLen = off-step, step
			if len(readBytes(t, h, step, off)) != step {
				t.Fatal("short demand")
			}
			waitUntil(t, "unconfirmed prediction", flightFree(h.path, start))
			if !isScanRead(h) || h.playbackIsLive() || h.hasSlot.Load() || pumpStateFor(h.path) != nil || len(masterDataSemaphore) != 0 {
				t.Fatal("unexpected playback, pump or slot")
			}
			if (len(fe.aheadCalls()) == 0) != (kind == "hit") {
				t.Fatal("wrong demand path")
			}
			if calls := fe.blockCalls(); kind == "miss" {
				if len(calls) != 1 || calls[0].off != start || !raCache.Covered(h.path, start, start+4*mb-1) {
					t.Fatalf("missing next-chunk prediction: %+v", calls)
				}
			} else if len(calls) != 0 {
				t.Fatalf("unexpected prediction: %+v", calls)
			}
		})
	}
}
