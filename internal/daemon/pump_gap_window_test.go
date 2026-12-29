package daemon

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/native"
)

// The pump has parked past its 52 MiB lead. Three consecutive holes
// separate the player from an intact suffix, all inside the 26 MiB margin.
func TestPumpGapRestoresDistantRunWhileParked(t *testing.T) {
	fe, h, ps := gapPump(t)
	const chunk = 4 * mb
	const cursor = gapStart + 56*mb
	const first = gapStart + 3*chunk
	buf := make([]byte, chunk)
	for off := gapStart; off < cursor; off += chunk {
		if off < first || off >= first+3*chunk {
			fillPattern(buf, off)
			raCache.Put(h.path, off, off+chunk-1, buf)
		}
	}
	pm := &native.FilePieceMap{PieceLen: chunk, First: int(gapStart / chunk), Complete: make([]bool, 14)}
	synctest.Test(t, func(t *testing.T) {
		h.lastRead.Store(time.Now().UnixNano())
		h.lastActivityTime = time.Now()
		checkRun := func(end int64) {
			t.Helper()
			ahead, _, gap := computeAhead(h.requestEnd, cursor, pm, func(off, limit int64) int64 {
				return raCache.CoveredRun(h.path, off, limit)
			})
			if h.requestEnd+ahead != end || (gap == nil) != (end == cursor) || gap != nil && *gap != end {
				t.Fatalf("continuous through %d, want %d (gap known=%t)", h.requestEnd+ahead, end, gap != nil)
			}
		}
		checkRun(first)
		var finished time.Time
		fe.blockFn = func(i int, off int64, p []byte) (int, error) {
			if off != first+int64(i)*chunk || int64(len(p)) != chunk || ps.pumpOff.Load() != cursor {
				t.Fatalf("repair %d at %d length %d, cursor %d", i, off, len(p), ps.pumpOff.Load())
			}
			checkRun(off)
			if i > 0 && time.Since(finished) != 500*time.Millisecond {
				t.Fatalf("repair %d started %v after previous completion", i, time.Since(finished))
			}
			time.Sleep(200 * time.Millisecond)
			fillPattern(p, off)
			finished = time.Now()
			return len(p), nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		r := &fakeReader{}
		h.nativePump(ctx, r, cursor, ps)
		if got := fe.blockCalls(); len(got) != 3 || len(r.readCalls()) != 0 || ps.pumpOff.Load() != cursor {
			t.Fatalf("repairs=%+v, forward reads=%v, cursor=%d", got, r.readCalls(), ps.pumpOff.Load())
		}
		checkRun(cursor)
		for off := first; off < first+3*chunk; off += chunk {
			fillPattern(buf, off)
			if !bytes.Equal(raCache.Get(h.path, off, off+chunk-1), buf) {
				t.Fatalf("wrong repaired bytes at %d", off)
			}
		}
	})
}

// Verified pieces bridge the first six chunks. The next has only a RAM
// prefix. Its start is exactly 23 MiB past the player.
func TestPumpGapDistantPartialChunk(t *testing.T) {
	for _, outcome := range []string{"evicted", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			const chunk = 4 * mb
			const target = gapStart + 6*chunk
			raCache.Put(h.path, target, target+mb-1, wantPattern(int(mb), target))
			sessionFilePieces = func(_ string, _ int, from, limit int64) *native.FilePieceMap {
				if from != h.requestEnd || limit > target+chunk {
					t.Errorf("unexpected piece lookup %d..%d", from, limit)
				}
				return &native.FilePieceMap{PieceLen: chunk, First: int(gapStart / chunk),
					Complete: []bool{true, true, true, true, true, true, false}}
			}
			if outcome == "failed" {
				fe.blockFn = func(int, int64, []byte) (int, error) { return 0, context.DeadlineExceeded }
			}
			synctest.Test(t, func(t *testing.T) {
				h.lastRead.Store(time.Now().UnixNano())
				h.lastActivityTime = time.Now()
				var g pumpGap
				visit := func(share int64) bool {
					time.Sleep(500 * time.Millisecond)
					return g.repair(t.Context(), h, ps, gapStart+56*mb, chunk, h.lastOff, share)
				}
				if visit(56 * mb) { // 22 MiB margin
					t.Fatal("repair crossed the sampled margin")
				}
				key := h.demandKey(fmt.Sprintf("%s:%d", h.path, target))
				app.inFlightFetches.Store(key, &fetchFlight{})
				if visit(58 * mb) { // 23 MiB margin
					t.Fatal("repair competed with demand")
				}
				app.inFlightFetches.Delete(key)
				engineQuiet(t, fe)
				if !visit(58 * mb) {
					t.Fatal("no repair at the must-serve boundary after demand cleared")
				}
				if outcome == "evicted" {
					if !bytes.Equal(raCache.Get(h.path, target, target+chunk-1), wantPattern(int(chunk), target)) {
						t.Fatal("missing or incorrect repair")
					}
					raCache.Drop(h.path, target, target+1)
				} else if !bytes.Equal(raCache.Get(h.path, target, target+mb-1), wantPattern(int(mb), target)) {
					t.Fatal("failed repair lost the existing prefix")
				}
				if visit(64 * mb) {
					t.Fatal("retried the same target without reader progress")
				}
				if got := fe.blockCalls(); len(got) != 1 || got[0] != (blockCall{h.hash, h.fileID, target, int(chunk)}) {
					t.Fatalf("repair calls = %+v", got)
				}
			})
		})
	}
}

// A verified prefix lets us model distant holes without filling RAM.
func verifiedGapPrefix(n int) {
	sessionFilePieces = func(_ string, _ int, from, limit int64) *native.FilePieceMap {
		const piece = 4 * mb
		first := from / piece
		pm := &native.FilePieceMap{PieceLen: piece, First: int(first), Complete: make([]bool, (limit-1)/piece-first+1)}
		for i := range pm.Complete {
			pm.Complete[i] = first+int64(i) < gapStart/piece+int64(n)
		}
		return pm
	}
}

func TestPumpGapDistantAdmission(t *testing.T) {
	const chunk = 4 * mb
	for _, name := range []string{"pressure", "demand", "waiter", "last slot", "share shrinks", "cancel"} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			verifiedGapPrefix(4)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "pressure":
				defer piecePressure.active.Store(piecePressure.active.Swap(true))
			case "demand":
				fetchMetrics.inFlight[demandDirect].Add(1)
				defer fetchMetrics.inFlight[demandDirect].Add(-1)
			case "waiter":
				defer dataSlotWaits.Finish(dataSlotWaits.Start(), nil)
			case "last slot":
				for len(masterDataSemaphore) < cap(masterDataSemaphore)-1 {
					masterDataSemaphore <- struct{}{}
				}
			case "share shrinks", "cancel":
				fe.blockFn = func(_ int, _ int64, p []byte) (int, error) {
					if name == "cancel" {
						cancel()
					} else {
						registerPump(t, "/test/second.mkv", true)
					}
					return len(p), nil
				}
			}
			var g pumpGap
			pressure, demand, slots := repairStats.pressure.Load(), repairStats.demand.Load(), repairStats.slots.Load()
			attempt := g.repair(ctx, h, ps, gapStart+56*mb, chunk, h.lastOff, gapShare(h, chunk))
			if attempt != (fe.blockFn != nil) || raCache.Exists(h.path, gapStart+4*chunk) {
				t.Fatal("incorrect admission or published stale chunk")
			}
			if repairStats.pressure.Load()-pressure != int64(boolToInt(name == "pressure")) ||
				repairStats.demand.Load()-demand != int64(boolToInt(name == "demand")) ||
				repairStats.slots.Load()-slots != int64(boolToInt(name == "waiter" || name == "last slot")) {
				t.Fatal("wrong deferral counters")
			}
			if !attempt && name != "last slot" {
				verifiedGapPrefix(2)
				g.next = time.Time{}
				if !g.repair(ctx, h, ps, gapStart+56*mb, chunk, h.lastOff, gapShare(h, chunk)) {
					t.Fatal("lost urgent repair")
				}
			}
		})
	}
}

func TestPumpGapDistantRetryOnlyWhenNear(t *testing.T) {
	fe, h, ps := gapPump(t)
	const chunk = 4 * mb
	verifiedGapPrefix(5)
	fe.blockFn = func(int, int64, []byte) (int, error) { return 0, context.DeadlineExceeded }
	var g pumpGap
	for i, want := range []bool{true, false, false, true, true} {
		g.next = time.Time{}
		if got := g.repair(t.Context(), h, ps, gapStart+56*mb, chunk, h.lastOff, gapShare(h, chunk)); got != want {
			t.Fatalf("player chunk %d attempted = %t, want %t", i, got, want)
		}
		h.lastOff += chunk
		h.requestEnd += chunk
	}
}

func TestPumpGapDistantRechecksAdmission(t *testing.T) {
	fe, h, ps := gapPump(t)
	const chunk = 4 * mb
	const target = gapStart + 3*chunk
	g := pumpGap{base: gapStart}
	attempts, deferred := pumpRepairAttempts.Load(), repairStats.demand.Load()
	held := len(masterDataSemaphore)
	// Demand appeared after the initial check. Exercise the admission
	// step directly, with room in the slot pool.
	fetchMetrics.inFlight[demandAhead].Add(1)
	attempted, published := g.fetch(t.Context(), h, ps, chunk, target, h.requestEnd, func() bool { return true })
	fetchMetrics.inFlight[demandAhead].Add(-1)
	if attempted || published || pumpRepairAttempts.Load() != attempts || repairStats.demand.Load() != deferred+1 {
		t.Fatal("distant repair started despite outstanding demand")
	}
	if len(masterDataSemaphore) != held || !flightFree(h.path, target)() || ps.gapRead.Load() != nil {
		t.Fatal("deferred repair leaked a reservation or slot")
	}
	engineQuiet(t, fe)
	// No retry penalty. Pressure after admission must not discard a good fill.
	verifiedGapPrefix(3)
	defer piecePressure.active.Store(piecePressure.active.Load())
	fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
		piecePressure.active.Store(true)
		fillPattern(p, off)
		return len(p), nil
	}
	if !g.repair(t.Context(), h, ps, gapStart+56*mb, chunk, h.lastOff, 64*mb) ||
		!bytes.Equal(raCache.Get(h.path, target, target+chunk-1), wantPattern(int(chunk), target)) {
		t.Fatal("repair missed after demand drained or discarded under later pressure")
	}
}

func TestPumpGapPreservesExistingRepair(t *testing.T) {
	fe, h, ps := gapPump(t)
	const chunk = 4 * mb
	const target = gapStart + 3*chunk
	verifiedGapPrefix(3)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	active := &gapRead{owner: engineHandle(h.path, h.size), gap: gapStart, cancel: cancel}
	ps.gapRead.Store(active)
	held, attempts := len(masterDataSemaphore), pumpRepairAttempts.Load()
	var g pumpGap
	visit := func() bool { return g.repair(t.Context(), h, ps, gapStart+56*mb, chunk, h.lastOff, 64*mb) }
	if visit() || ps.repairFor(active.owner) != active || ctx.Err() != nil {
		t.Fatal("competing repair displaced or canceled the active owner")
	}
	engineQuiet(t, fe)
	if len(masterDataSemaphore) != held || !flightFree(h.path, target)() || pumpRepairAttempts.Load() != attempts {
		t.Fatal("competing repair leaked capacity or counted an attempt")
	}
	ps.gapRead.Store(nil)
	g.next = time.Time{}
	if !visit() || !raCache.Covered(h.path, target, target+chunk-1) {
		t.Fatal("contention consumed the target's retry")
	}
}

func TestPumpGapFollowupBeforeForwardRead(t *testing.T) {
	fe, h, ps := gapPump(t)
	const cursor = gapStart + 32*mb
	verifiedGapPrefix(3)
	synctest.Test(t, func(t *testing.T) {
		h.lastRead.Store(time.Now().UnixNano())
		h.lastActivityTime = time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		r := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
			if off != cursor || len(fe.blockCalls()) != 4 {
				t.Errorf("forward read at %d with outstanding holes, repairs=%v", off, fe.blockCalls())
			}
			cancel()
			return len(p), nil
		}}
		h.nativePump(ctx, r, cursor, ps)
		if len(r.readCalls()) != 1 {
			t.Fatal("forward reader did not resume")
		}
	})
}

func TestPumpGapBoundedLookupFallback(t *testing.T) {
	t.Run("near in RAM", func(t *testing.T) {
		fe, h, ps := gapPump(t)
		const chunk = 4 * mb
		buf := make([]byte, chunk)
		for off := gapStart; off < gapStart+3*chunk; off += chunk {
			raCache.Put(h.path, off, off+chunk-1, buf)
		}
		checked := false
		pumpGapFilePieces = func(string, int, int64, int64, int) *native.FilePieceMap {
			checked = true
			return nil
		}
		sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
			t.Fatal("blocking fallback despite full near coverage in RAM")
			return nil
		}
		var g pumpGap
		if g.repair(t.Context(), h, ps, gapStart+56*mb, chunk, h.lastOff, 64*mb) || !checked {
			t.Fatal("expected only a bounded lookup")
		}
		engineQuiet(t, fe)
	})
	for _, n := range []int{2, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			_, h, ps := gapPump(t)
			verifiedGapPrefix(n)
			legacy := sessionFilePieces
			sessionFilePieces = func(hash string, file int, from, limit int64) *native.FilePieceMap {
				if limit > gapStart+12*mb {
					t.Fatalf("blocking lookup extended to %d", limit)
				}
				return legacy(hash, file, from, limit)
			}
			calls := 0
			pumpGapFilePieces = func(_ string, _ int, _, limit int64, maxPieces int) *native.FilePieceMap {
				calls++
				want := gapStart + 36*mb
				if calls > 1 {
					want = gapStart + 12*mb // fixed fallback window after publication
				}
				if limit != want || maxPieces <= 0 || maxPieces > 16384 {
					t.Fatalf("unbounded lookup limit=%d maxPieces=%d", limit, maxPieces)
				}
				return nil // the engine lock is busy
			}
			var g pumpGap
			if got := g.repair(t.Context(), h, ps, gapStart+128*mb, 4*mb, h.lastOff, 256*mb); got != (n == 2) || calls == 0 {
				t.Fatalf("attempt=%t bounded lookups=%d", got, calls)
			}
		})
	}
}
