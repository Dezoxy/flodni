package daemon

import (
	"context"
	"flodni/internal/readahead"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func viewerEvent(t *testing.T, event, uuid string) {
	t.Helper()
	payload := strings.Replace(evPayload("media."+event), "{", fmt.Sprintf(`{"Player":{"uuid":%q},`, uuid), 1)
	postWebhook(t, payload)
}

func TestMultiViewerStops(t *testing.T) {
	for _, tt := range []struct {
		name         string
		plays, stops []string
	}{
		{"duplicate play", []string{"a", "a"}, []string{"a"}},
		{"duplicate stop", []string{"a", "b"}, []string{"b", "b", "a"}},
		{"first viewer leaves", []string{"a", "b"}, []string{"a", "b"}},
		{"anonymous then exact", []string{"a", "b"}, []string{"", "b"}},
		{"all anonymous, no reader evidence", []string{"", ""}, []string{""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := playedEnv(t)
			// A stale descriptor must not veto the last stop.
			registerHandle(t, newTestHandle(path))
			var cancelled atomic.Bool
			pump := &NativePumpState{cancel: func() { cancelled.Store(true) }}
			app.activePumps.Store(path, pump)
			t.Cleanup(func() { app.activePumps.Delete(path) })
			for _, id := range tt.plays {
				viewerEvent(t, "play", id)
				viewerEvent(t, "resume", id)
			}
			for i, id := range tt.stops {
				viewerEvent(t, "stop", id)
				_, running := app.activePumps.Load(path)
				alive := i < len(tt.stops)-1
				if running != alive || playbackConfirmed(path) != alive || cancelled.Load() == alive {
					t.Fatalf("stop %d running=%v confirmed=%v canceled=%v", i, running, playbackConfirmed(path), cancelled.Load())
				}
			}
			viewerEvent(t, "play", "a")
			viewerEvent(t, "stop", "a")
			if playbackConfirmed(path) {
				t.Fatal("replay inherited a stopped viewer")
			}
		})
	}
}

func TestMultiViewerAnonymousStopRequiresIndependentReadEvidence(t *testing.T) {
	path, _ := playedEnv(t)
	useTestGlobals(t)
	a, b := newTestHandle(path), newTestHandle(path)
	registerHandle(t, a, b)
	a.isPrimaryHandle.Store(true)
	for i, h := range []*MkvHandle{a, b} {
		h.lastOff = int64(i+1) * gb
		h.lastRead.Store(time.Now().UnixNano())
		h.streamedOnce.Store(true)
		h.seqRun.Store(80)
		h.sequentialBytes.Store(20 * mb)
	}
	viewerEvent(t, "play", "")
	viewerEvent(t, "play", "")
	viewerEvent(t, "stop", "")
	if !playbackConfirmed(path) {
		t.Fatal("anonymous stop canceled two sustained readers")
	}
	viewerEvent(t, "stop", "")
	if playbackConfirmed(path) {
		t.Fatal("stale handles prevented final stop")
	}
}

func TestMultiViewerStopsExpireAndIgnoreEarlierReceipts(t *testing.T) {
	ps := &PlaybackState{Path: "/test/x"}
	now := time.Now()
	ps.confirmSource(now.Add(-viewerLifetime), true, false, 0, 1)
	ps.confirmSource(now, true, false, 0, 2)
	if stop := ps.stopViewerWebhook(ps.Path, now.Add(-time.Second), 2); !stop.IsZero() || !ps.GetStatus() {
		t.Fatal("late old stop killed a more recent replay")
	}
	if stop := ps.stopViewerWebhook(ps.Path, now.Add(time.Second), 2); stop.IsZero() || ps.GetStatus() {
		t.Fatal("expired viewer prevented stop")
	}
}

func TestMultiViewerStaggeredPlayback(t *testing.T) {
	const path = "/test/staggered.mkv"
	const first, second = 2 * gb, 3 * gb
	sim := newPumpSim(t, path, 8*gb, first, 0)
	a := sim.open("a")
	a.readRange(first, 4*mb, probeStep)
	b := sim.open("b")
	next := first + 4*mb
	before := multiViewerFills.Load()
	streamAlongside(a, b, second, 40, &next)
	if got := playbackOffsets(path); len(got) != 1 {
		t.Fatalf("10 MiB probe became a reader %v", got)
	}
	streamAlongside(a, b, second+40*probeStep, 36, &next)
	waitUntil(t, "secondary read-ahead", func() bool { return multiViewerFills.Load() > before })
	if got := playbackOffsets(path); !slices.Contains(got, next) || !slices.Contains(got, second+76*probeStep) || len(got) != 2 {
		t.Fatalf("positions %v", got)
	}
	if sim.primaryOwner() != "[a]" || currentPumpBudget(path).streams != 2 {
		t.Fatalf("primary=%v budget=%+v", sim.primaryOwner(), currentPumpBudget(path))
	}
	b.release()
	if got := playbackOffsets(path); len(got) != 1 || got[0] != next {
		t.Fatalf("released reader retained %v", got)
	}
	a.release()
}

func TestMultiViewerEligibility(t *testing.T) {
	newTestApp(t)
	useTestGlobals(t)
	const path = "/test/two.mkv"
	a, b := newTestHandle(path), newTestHandle(path)
	registerHandle(t, a, b)
	a.isPrimaryHandle.Store(true)
	now := time.Now()
	for _, h := range []*MkvHandle{a, b} {
		h.lastOff = 2 * gb
		h.lastRead.Store(now.UnixNano())
		h.streamedOnce.Store(true)
		h.seqRun.Store(12)
	}
	if got := playbackOffsets(path); len(got) != 0 {
		t.Fatalf("unconfirmed scan got protection: %v", got)
	}
	ps := &PlaybackState{Path: path, Hash: a.hash}
	app.playbackRegistry.Store(path, ps)
	ps.confirmSource(now, true, false, 0, 1)
	ps.confirmSource(now, true, false, 0, 2)
	if got := playbackOffsets(path); len(got) != 1 {
		t.Fatalf("same position counted twice: %v", got)
	}
	b.lastOff = 3 * gb
	if got := playbackOffsets(path); len(got) != 2 {
		t.Fatalf("second confirmed position missing: %v", got)
	}
	b.lastRead.Store(now.Add(-2 * primaryActiveWindow()).UnixNano())
	if got := playbackOffsets(path); len(got) != 1 {
		t.Fatalf("stale position still counted: %v", got)
	}
}

func TestMultiViewerFillYieldsAndCancels(t *testing.T) {
	for _, name := range []string{"pressure", "slot", "release", "replacement", "stop"} {
		t.Run(name, func(t *testing.T) {
			fe := useEngineReadPath(t)
			const path = "/test/two.mkv"
			a, b := engineHandle(path, 8*gb), engineHandle(path, 8*gb)
			registerHandle(t, a, b)
			registerPump(t, path, true)
			a.isPrimaryHandle.Store(true)
			a.lastOff, b.lastOff = 2*gb, 3*gb
			for _, h := range []*MkvHandle{a, b} {
				h.lastRead.Store(time.Now().UnixNano())
				h.streamedOnce.Store(true)
				h.seqRun.Store(80)
				h.sequentialBytes.Store(20 * mb)
				h.ram = raCache.OpenSource(path, h.hash, h.fileID, h.size)
				if !h.ram.Bind(h.hash, h.fileID, h.size) {
					t.Fatal("bind")
				}
				t.Cleanup(h.ram.Release)
			}
			started, finish := make(chan struct{}), make(chan struct{})
			fe.blockContextFn = func(ctx context.Context, _ string, _ int, _ int64, p []byte) (int, error) {
				close(started)
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-finish:
					return len(p), nil
				}
			}
			switch name {
			case "pressure":
				old := piecePressure.active.Swap(true)
				defer piecePressure.active.Store(old)
			case "slot":
				masterDataSemaphore = make(chan struct{}, 1)
			}
			b.fillSecondary()
			if name == "pressure" || name == "slot" {
				if b.secondary.Load() != nil || len(masterDataSemaphore) != 0 {
					t.Fatal("speculation took a slot")
				}
				return
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no secondary fill")
			}
			b.fillSecondary() // no extra slot
			if len(masterDataSemaphore) != 1 {
				t.Fatal("unbounded secondary fills")
			}
			switch name {
			case "release":
				_ = b.Release(context.Background())
			case "replacement":
				raCache.Retire(path)
				close(finish)
			case "stop":
				ps, _ := app.playbackRegistry.Load(path)
				ps.(*PlaybackState).SetHealthy(false)
				close(finish)
			}
			waitUntil(t, "end of secondary fetch", flightFree(path, 3*gb))
			if raCache.Exists(path, 3*gb) || len(masterDataSemaphore) != 0 {
				t.Fatal("stale fill published or leaked slot")
			}
		})
	}
}

func TestMultiViewerInactivePrimaryCannotVetoAnonymousStop(t *testing.T) {
	path, _ := playedEnv(t)
	useTestGlobals(t)
	a, b := newTestHandle(path), newTestHandle(path)
	registerHandle(t, a, b)
	a.isPrimaryHandle.Store(true)
	for i, h := range []*MkvHandle{a, b} {
		h.lastOff = int64(i+1) * gb
		h.lastRead.Store(time.Now().UnixNano())
		h.streamedOnce.Store(true)
		h.seqRun.Store(80)
		h.sequentialBytes.Store(20 * mb)
	}
	a.lastRead.Store(time.Now().Add(-2 * primaryActiveWindow()).UnixNano())
	viewerEvent(t, "play", "")
	viewerEvent(t, "stop", "")
	if playbackConfirmed(path) {
		t.Fatal("stale primary blocked the last stop")
	}
}

func TestMultiViewerEvidenceBounded(t *testing.T) {
	var evidence viewerEvidence
	start := time.Now()
	for id := 1; id <= maxViewerEvidence*2; id++ {
		evidence.record(uint64(id), start.Add(time.Duration(id)*time.Second), true)
	}
	if len(evidence.receipts) != maxViewerEvidence || evidence.active(start.Add(time.Minute)) != maxViewerEvidence {
		t.Fatalf("unbounded evidence count: %d", len(evidence.receipts))
	}
	if evidence.active(start.Add(viewerLifetime+time.Minute)) != 0 {
		t.Fatal("expired identities retained")
	}
}

func TestMultiViewerMixedStops(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stops []string
	}{
		{"named leaves first", []string{"a", "a", ""}},
		{"anonymous leaves first", []string{"", "a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := playedEnv(t)
			useTestGlobals(t)
			a, b := newTestHandle(path), newTestHandle(path)
			registerHandle(t, a, b)
			a.isPrimaryHandle.Store(true)
			for i, h := range []*MkvHandle{a, b} {
				h.lastOff = int64(i+1) * gb
				h.lastRead.Store(time.Now().UnixNano())
				h.streamedOnce.Store(true)
				h.seqRun.Store(80)
				h.sequentialBytes.Store(20 * mb)
			}
			viewerEvent(t, "play", "a")
			viewerEvent(t, "play", "")
			for i, id := range tt.stops {
				viewerEvent(t, "stop", id)
				if alive := playbackConfirmed(path); alive != (i < len(tt.stops)-1) {
					t.Fatalf("stop %d, confirmed %v", i, alive)
				}
			}
		})
	}
}

func TestMultiViewerStopReceivedBeforeNewPlayer(t *testing.T) {
	ps := &PlaybackState{Path: "/test/delayed.mkv"}
	start := time.Now()
	ps.confirmSource(start, true, false, 0, 1)
	ps.confirmSource(start.Add(2*time.Second), true, false, 0, 2)
	if stop := ps.stopViewerWebhook(ps.Path, start.Add(time.Second), 1); !stop.IsZero() || !ps.GetStatus() {
		t.Fatal("late stop killed a newer viewer")
	}
	if stop := ps.stopViewerWebhook(ps.Path, start.Add(3*time.Second), 2); stop.IsZero() || ps.GetStatus() {
		t.Fatal("delayed stop left a stale owner")
	}
}

func TestMultiViewerTailContinuation(t *testing.T) {
	const path = "/test/staggered-tail.mkv"
	const size, first = 8 * gb, 2 * gb
	tail := size - tailProbeZoneSize(size)
	sim := newPumpSim(t, path, size, first, 0)
	a := sim.open("a")
	a.readRange(first, 4*mb, probeStep)
	b := sim.open("b")
	next := first + 4*mb
	streamAlongside(a, b, tail-18*mb, 72, &next)
	if got := playbackOffsets(path); !slices.Contains(got, tail) || len(got) != 2 {
		t.Fatalf("secondary never qualified before the tail: %v", got)
	}
	streamAlongside(a, b, tail, 8, &next)
	if got := playbackOffsets(path); !slices.Contains(got, tail+8*probeStep) || len(got) != 2 || sim.primaryOwner() != "[a]" {
		t.Fatalf("continuous tail playback lost priority or took the pump: %v primary=%v", got, sim.primaryOwner())
	}
	probe := sim.open("probe")
	probe.read(size-probeStep, probeStep)
	if got := playbackOffsets(path); len(got) != 2 || probe.h.secondaryPlayback() || sim.primaryOwner() != "[a]" {
		t.Fatalf("tail index probe claimed playback: %v primary=%v", got, sim.primaryOwner())
	}
	probe.release()
	a.release()
	b.read(tail+8*probeStep, probeStep)
	if sim.primaryOwner() != "[b]" {
		t.Fatalf("surviving reader failed to take over in tail: %v", sim.primaryOwner())
	}
	b.release()
}

func TestMultiViewerSecondaryRetry(t *testing.T) {
	for _, name := range []string{"fast error", "immediately evicted"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fe := useEngineReadPath(t)
				const path = "/test/retry.mkv"
				const chunk = 16 * mb
				cfg := *gc()
				cfg.ReadAheadBase, cfg.ReadAheadBudget = chunk, 2*chunk
				globalConfig.Store(&cfg)
				readBufferPool = &sync.Pool{New: func() any { b := make([]byte, chunk); return &b }}
				raCache = readahead.New(readahead.Config{
					Base: func() int64 { return chunk }, Budget: func() int64 { return 2 * chunk },
					PlaybackOffsets: playbackOffsets, Logf: func(string, ...any) {}, Go: func(f func()) { go f() },
				})
				a, b := engineHandle(path, 8*gb), engineHandle(path, 8*gb)
				registerHandle(t, a, b)
				registerPump(t, path, true)
				a.isPrimaryHandle.Store(true)
				for i, h := range []*MkvHandle{a, b} {
					start := int64(i+2) * gb
					h.lastOff = start + mb
					h.lastRead.Store(time.Now().UnixNano())
					h.streamedOnce.Store(true)
					h.seqRun.Store(80)
					h.sequentialBytes.Store(20 * mb)
					raCache.Put(path, start, start+chunk-1, make([]byte, chunk))
				}
				fe.blockFn = func(_ int, _ int64, p []byte) (int, error) {
					if name == "fast error" {
						return 0, io.ErrUnexpectedEOF
					}
					return len(p), nil
				}
				before := multiViewerFills.Load()
				for range 4 {
					b.fillSecondary()
					synctest.Wait()
					atomic.AddInt64(&b.lastOff, probeStep)
				}
				if got := multiViewerFills.Load() - before; got != 0 || raCache.Exists(path, 3*gb+chunk) {
					t.Errorf("no-progress fill counted or displaced a current chunk: fills=%d", got)
				}
				if calls := fe.blockCalls(); len(calls) != 1 || calls[0].off != 3*gb+chunk {
					t.Fatalf("expected a single attempt on this gap, got %v", calls)
				}
				time.Sleep(3 * time.Second)
				b.fillSecondary()
				synctest.Wait()
				if len(fe.blockCalls()) != 2 {
					t.Fatal("gap not retried after cooldown")
				}
			})
		})
	}
}

func TestMultiViewerReconfirmAfterAnonymousStop(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		plays, refreshed, stops []string
	}{
		{"both return", []string{"a", "b"}, []string{"a", "b"}, []string{"a", "b"}},
		{"only one returns", []string{"a", "b"}, []string{"a"}, []string{"a"}},
		{"unconfirmed leaves first", []string{"a", "b"}, []string{"a"}, []string{"b", "a"}},
		{"two of three return", []string{"a", "b", "c"}, []string{"b", "a"}, []string{"b", "a"}},
		{"all three return", []string{"a", "b", "c"}, []string{"c", "a", "b"}, []string{"c", "b", "a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := playedEnv(t)
			for _, id := range tt.plays {
				viewerEvent(t, "play", id)
			}
			viewerEvent(t, "stop", "")
			for _, id := range tt.refreshed {
				viewerEvent(t, "play", id)
			}
			ps, _ := app.playbackRegistry.Load(path)
			if paired := ps.(*PlaybackState).multipleViewers(); paired != (len(tt.refreshed) > 1) {
				t.Errorf("multiple viewers after reconfirmation = %v", paired)
			}
			for i, id := range tt.stops {
				viewerEvent(t, "stop", id)
				if alive := playbackConfirmed(path); alive != (i < len(tt.stops)-1) {
					t.Fatalf("stop %d, confirmed %v", i, alive)
				}
			}
		})
	}
}

func TestMultiViewerAnonymousReceiptLifetime(t *testing.T) {
	var e viewerEvidence
	start := time.Now()
	at := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	e.record(1, at(0), true)
	e.record(2, at(1), true)
	e.preserve(0, at(2), false, false)
	e.record(1, at(3), true)
	e.record(1, at(1), true) // late, older confirmation
	if got := e.active(at(4)); got != 1 {
		t.Fatalf("stale confirmation restored a viewer: %d", got)
	}
	e.record(3, at(4), true)
	if got := e.active(at(4)); got != 2 {
		t.Fatalf("new viewer lost: %d", got)
	}
	if got := e.active(at(1).Add(viewerLifetime)); got != 2 {
		t.Fatalf("expired receipt discounted a fresh viewer: %d", got)
	}
	// The second departure can apply to a newer group. Refreshing the
	// first group must not carry two discounts over to the later one.
	e.preserve(0, at(5), false, false)
	e.record(2, at(6), true)
	e.record(1, at(7), true)
	if got := e.active(at(8)); got != 2 {
		t.Fatalf("departures overlapped fresh receipts: %d", got)
	}
	for i := 4; i <= maxViewerEvidence*2; i++ {
		e.record(uint64(i), at(i+8), true)
	}
	if got := e.active(at(60)); got != maxViewerEvidence {
		t.Fatalf("displaced receipts discounted new viewers: %d", got)
	}
}

func TestMultiViewerExpiredGroupCannotAbsorbLaterDeparture(t *testing.T) {
	var e viewerEvidence
	start := time.Now()
	at := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	e.record(1, start.Add(-viewerLifetime+3*time.Second), true)
	e.record(2, at(1), true)
	e.preserve(0, at(2), false, false)
	// The first receipt expires. The second group has three candidates
	// and two departures, one from each group.
	e.record(3, at(4), true)
	e.record(4, at(5), true)
	e.preserve(0, at(6), false, false)
	e.record(2, at(7), true)
	e.record(3, at(8), true)
	if got := e.active(at(9)); got != 2 {
		t.Fatalf("later departure lost when older receipt expired: %d", got)
	}
}

func TestMultiViewerDelayedAnonymousStopAfterResume(t *testing.T) {
	for _, oldStopsFirst := range []bool{false, true} {
		var e viewerEvidence
		start := time.Now()
		e.record(1, start, true)
		e.record(2, start, true)
		e.record(2, start.Add(2*time.Second), false)
		e.preserve(0, start.Add(time.Second), false, false)
		if got := e.active(start.Add(2 * time.Second)); got != 1 {
			t.Errorf("older anonymous stop left %d viewers, want only the newer resume", got)
		}
		if oldStopsFirst && !e.preserve(1, start.Add(3*time.Second), false, false) {
			t.Fatal("late anonymous stop consumed a newer resume")
		}
		if e.preserve(2, start.Add(4*time.Second), false, false) {
			t.Fatal("stale evidence prevented final stop")
		}
	}
}

func TestMultiViewerLateConfirmationsBeforeDeparture(t *testing.T) {
	var e viewerEvidence
	start := time.Now()
	e.record(1, start, true)
	e.record(2, start, true)
	e.preserve(0, start.Add(2*time.Second), false, false)
	e.record(1, start.Add(time.Second), true)
	e.record(2, start.Add(time.Second), true)
	if got := e.active(start.Add(3 * time.Second)); got != 1 {
		t.Fatalf("delayed confirmations predating a stop restored a viewer: %d", got)
	}
	for i := range maxViewerEvidence * 3 {
		now := start.Add(time.Duration(4+i) * time.Second)
		e.record(1, now, true)
		e.record(2, now, true)
		e.preserve(0, now.Add(time.Millisecond), false, false)
		if len(e.unassigned) > maxViewerEvidence || e.active(now.Add(time.Millisecond)) != 1 {
			t.Fatalf("departure history grew or masked new receipts on cycle %d", i)
		}
	}
}
