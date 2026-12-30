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

func TestMultiViewerDuplicateStopFencesResume(t *testing.T) {
	for _, tt := range []struct {
		name   string
		resume int
		joined bool
	}{
		{"older", 3, false},
		{"equal", 4, false},
		{"newer", 5, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/duplicate-stop.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(1), true, false, 0, 1)
			ps.confirmSource(at(1), true, false, 0, 2)
			for _, i := range []int{2, 4, 2} {
				if !ps.stopViewerWebhook(ps.Path, at(i), 1).IsZero() || !ps.GetStatus() {
					t.Fatal("duplicate stop ended the other viewer")
				}
			}
			before := ps.ConfirmedAt
			ps.confirmSource(at(tt.resume), false, false, 0, 1)
			if !tt.joined && !ps.ConfirmedAt.Equal(before) {
				t.Error("stale resume refreshed the remaining viewer")
			}
			if ps.stopViewerWebhook(ps.Path, at(6), 2).IsZero() != tt.joined || ps.GetStatus() != tt.joined {
				t.Fatal("last stop disagreed with the resume order")
			}
			if tt.joined && ps.stopViewerWebhook(ps.Path, at(7), 1).IsZero() {
				t.Fatal("resumed viewer could not stop")
			}
		})
	}
}

func TestMultiViewerFinalStopFencesConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name     string
		viewer   uint64
		received int
		play     bool
		started  bool
	}{
		{"older play", 1, 3, true, false},
		{"older resume", 1, 3, false, false},
		{"equal play", 1, 4, true, false},
		{"newer play", 1, 5, true, true},
		{"newer resume", 1, 5, false, true},
		{"another viewer", 2, 3, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/final-stop.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(1), true, false, 0, 1)
			stopped := ps.stopViewerWebhook(ps.Path, at(4), 1)
			if stopped.IsZero() || ps.GetStatus() {
				t.Fatal("final stop did not commit")
			}
			started, accepted := ps.confirmSource(at(tt.received), tt.play, false, 0, tt.viewer)
			if started != tt.started || accepted != tt.started || ps.GetStatus() != tt.started || ps.IsStopped == tt.started {
				t.Fatalf("started=%v accepted=%v healthy=%v stopped=%v", started, accepted, ps.GetStatus(), ps.IsStopped)
			}
			if !started && (!ps.ConfirmedAt.Equal(stopped) || !ps.SessionStart.Equal(at(1))) {
				t.Fatal("rejected confirmation changed playback timestamps")
			}
			if started && ps.stopViewerWebhook(ps.Path, at(6), tt.viewer).IsZero() {
				t.Fatal("a prior stop prevented the new viewer's final stop")
			}
		})
	}
}

func TestMultiViewerStopFenceRejectsWebhookSideEffects(t *testing.T) {
	path, key := playedEnv(t)
	raw, _ := app.playbackRegistry.Load(path)
	ps := raw.(*PlaybackState)
	// Give the stop a later receipt than the next webhook, even though
	// it finishes first. This player has no prior confirmation.
	stopped := ps.stopViewerWebhook(path, time.Now().Add(time.Minute), viewerID("a"))
	starts := playbackStarts.Load()
	viewerEvent(t, "play", "a")
	if stopped.IsZero() || !ps.ConfirmedAt.Equal(stopped) || ps.GetStatus() ||
		fileStates.IsPlayed(key) || playbackStarts.Load() != starts {
		t.Fatal("delayed play restarted or marked the stopped file")
	}
	viewerEvent(t, "play", "b")
	if !ps.GetStatus() || !fileStates.IsPlayed(key) || playbackStarts.Load() != starts+1 {
		t.Fatal("another player's play did not start normally")
	}
	viewerEvent(t, "stop", "b")
	if ps.GetStatus() {
		t.Fatal("another player's stop left stale playback")
	}
}

func TestMultiViewerStopFenceExpiry(t *testing.T) {
	now := time.Now()
	var e viewerEvidence
	e.merge(viewerReceipt{id: 1, at: now.Add(-viewerLifetime), stopped: true})
	e.merge(viewerReceipt{id: 2, at: now.Add(-viewerLifetime + time.Second), stopped: true})
	e.record(3, now, true)
	e.record(0, now, true)
	e.anonymousStop(now)
	e.readersThrough = now
	e.finish(now)
	if len(e.receipts) != 1 || e.receipts[0].id != 2 || !e.anonymousPlay.IsZero() || len(e.unassigned) != 0 || !e.readersThrough.IsZero() {
		t.Fatal("session cleanup must keep only unexpired stops")
	}
}

func TestMultiViewerStopAfterAnonymousReplay(t *testing.T) {
	for _, tt := range []struct {
		name   string
		viewer uint64
		stop   int
		keep   bool
	}{
		{"single anonymous viewer", 0, 4, false},
		{"stop before anonymous replay", 0, 2, true},
		{"another named viewer", 2, 4, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/replay-stop.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(1), true, false, 0, 1)
			if ps.stopViewerWebhook(ps.Path, at(2), 1).IsZero() {
				t.Fatal("first session did not end")
			}
			ps.confirmSource(at(3), true, false, 0, tt.viewer)
			if ps.stopViewerWebhook(ps.Path, at(tt.stop), 1).IsZero() != tt.keep || ps.GetStatus() != tt.keep {
				t.Fatal("old stop receipt changed the replay's stop decision")
			}
			if tt.keep && ps.stopViewerWebhook(ps.Path, at(5), tt.viewer).IsZero() {
				t.Fatal("remaining viewer could not stop")
			}
		})
	}
	t.Run("independent readers", func(t *testing.T) {
		var e viewerEvidence
		start := time.Now()
		e.merge(viewerReceipt{id: 1, at: start, stopped: true})
		e.record(0, start.Add(time.Second), true)
		if !e.preserve(1, start.Add(2*time.Second), true, time.Time{}) || e.preserve(0, start.Add(3*time.Second), true, time.Time{}) {
			t.Fatal("two readers should protect only the first departure")
		}
	})
}

func TestMultiViewerPreservedStopFencesFirstPlay(t *testing.T) {
	for _, tt := range []struct {
		name   string
		play   int
		joined bool
	}{
		{"delayed first play", 1, false},
		{"equal receipt", 2, false},
		{"later replay", 3, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/first-play.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(3), true, false, 0, 2)
			if !ps.stopViewerWebhook(ps.Path, at(2), 1).IsZero() || !ps.GetStatus() {
				t.Fatal("earlier stop ended a newer viewer")
			}
			if _, accepted := ps.confirmSource(at(tt.play), true, false, 0, 1); accepted != tt.joined {
				t.Errorf("play accepted=%v, want %v", accepted, tt.joined)
			}
			if ps.stopViewerWebhook(ps.Path, at(4), 2).IsZero() != tt.joined || ps.GetStatus() != tt.joined {
				t.Fatal("final stop disagreed with the delayed play order")
			}
			if tt.joined && ps.stopViewerWebhook(ps.Path, at(5), 1).IsZero() {
				t.Fatal("replayed viewer could not stop")
			}
		})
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

func sustainedViewerHandles(t *testing.T) string {
	t.Helper()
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
	return path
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
			path := sustainedViewerHandles(t)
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
	e.preserve(0, at(2), false, time.Time{})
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
	e.preserve(0, at(5), false, time.Time{})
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
	e.preserve(0, at(2), false, time.Time{})
	// The first receipt expires. The second group has three candidates
	// and two departures, one from each group.
	e.record(3, at(4), true)
	e.record(4, at(5), true)
	e.preserve(0, at(6), false, time.Time{})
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
		e.preserve(0, start.Add(time.Second), false, time.Time{})
		if got := e.active(start.Add(2 * time.Second)); got != 1 {
			t.Errorf("older anonymous stop left %d viewers, want only the newer resume", got)
		}
		if oldStopsFirst && !e.preserve(1, start.Add(3*time.Second), false, time.Time{}) {
			t.Fatal("late anonymous stop consumed a newer resume")
		}
		if e.preserve(2, start.Add(4*time.Second), false, time.Time{}) {
			t.Fatal("stale evidence prevented final stop")
		}
	}
}

func TestMultiViewerLateConfirmationsBeforeDeparture(t *testing.T) {
	var e viewerEvidence
	start := time.Now()
	e.record(1, start, true)
	e.record(2, start, true)
	e.preserve(0, start.Add(2*time.Second), false, time.Time{})
	e.record(1, start.Add(time.Second), true)
	e.record(2, start.Add(time.Second), true)
	if got := e.active(start.Add(3 * time.Second)); got != 1 {
		t.Fatalf("delayed confirmations predating a stop restored a viewer: %d", got)
	}
	for i := range maxViewerEvidence * 3 {
		now := start.Add(time.Duration(4+i) * time.Second)
		e.record(1, now, true)
		e.record(2, now, true)
		e.preserve(0, now.Add(time.Millisecond), false, time.Time{})
		if len(e.unassigned) > maxViewerEvidence || e.active(now.Add(time.Millisecond)) != 1 {
			t.Fatalf("departure history grew or masked new receipts on cycle %d", i)
		}
	}
}

func TestMultiViewerRefreshCannotReuseReaders(t *testing.T) {
	for _, tt := range []struct {
		name, first    string
		refresh, stops []string
	}{
		{"survivor refresh", "a", []string{"b"}, []string{"a", "b"}},
		{"anonymous departure", "", []string{"b", "b"}, []string{"b"}},
		{"both return", "", []string{"b", "a"}, []string{"a", "b"}},
		{"new player", "a", []string{"c"}, []string{"b", "c"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := sustainedViewerHandles(t)
			viewerEvent(t, "play", "a")
			viewerEvent(t, "play", "b")
			viewerEvent(t, "stop", tt.first)
			if !playbackConfirmed(path) {
				t.Fatal("first stop ended both plays")
			}
			for _, id := range tt.refresh {
				viewerEvent(t, "play", id)
			}
			for i, id := range tt.stops {
				viewerEvent(t, "stop", id)
				if alive := playbackConfirmed(path); alive != (i < len(tt.stops)-1) {
					t.Fatalf("stop %d, confirmed %v", i, alive)
				}
			}
			viewerEvent(t, "play", "")
			viewerEvent(t, "stop", "")
			if !playbackConfirmed(path) {
				t.Fatal("fresh playback lost independent read evidence")
			}
			viewerEvent(t, "stop", "")
			if playbackConfirmed(path) {
				t.Fatal("fresh playback ignored final stop")
			}
		})
	}
}

func TestMultiViewerFreshReaderAfterDeparture(t *testing.T) {
	for _, name := range []string{"new secondary", "new primary", "same readers", "same readers with replay", "short probe"} {
		t.Run(name, func(t *testing.T) {
			path, _ := playedEnv(t)
			useTestGlobals(t)
			reader := func(off int64) *MkvHandle {
				h := newTestHandle(path)
				h.openedAt = time.Now()
				h.lastOff = off
				h.lastRead.Store(h.openedAt.UnixNano())
				h.streamedOnce.Store(true)
				h.seqRun.Store(80)
				h.sequentialBytes.Store(20 * mb)
				registerHandle(t, h)
				return h
			}
			a, b := reader(gb), reader(2*gb)
			a.isPrimaryHandle.Store(true)
			var canceled atomic.Bool
			app.activePumps.Store(path, &NativePumpState{cancel: func() { canceled.Store(true) }})
			t.Cleanup(func() { app.activePumps.Delete(path) })
			viewerEvent(t, "play", "a")
			viewerEvent(t, "play", "b")
			viewerEvent(t, "stop", "a")
			if !playbackConfirmed(path) || canceled.Load() {
				t.Fatal("first departure ended the surviving playback")
			}
			switch name {
			case "same readers with replay":
				viewerEvent(t, "play", "a")
				viewerEvent(t, "stop", "a")
				viewerEvent(t, "stop", "a")
				if !playbackConfirmed(path) || canceled.Load() {
					t.Fatal("duplicate stop ended the surviving playback")
				}
			case "same readers":
				a.lastOff = 3 * gb
				a.lastRead.Store(time.Now().UnixNano())
			default:
				a.released.Store(true)
				c := reader(3 * gb)
				b.isPrimaryHandle.Store(name != "new primary")
				c.isPrimaryHandle.Store(name == "new primary")
				if name == "short probe" {
					c.sequentialBytes.Store(mb)
				}
			}
			viewerEvent(t, "play", "")
			viewerEvent(t, "stop", "b")
			keep := name == "new secondary" || name == "new primary"
			if playbackConfirmed(path) != keep || canceled.Load() == keep {
				t.Fatalf("confirmed=%v canceled=%v", playbackConfirmed(path), canceled.Load())
			}
			if keep {
				viewerEvent(t, "stop", "")
				if playbackConfirmed(path) || !canceled.Load() {
					t.Fatal("same handles vetoed the final stop twice")
				}
			}
		})
	}
}

func TestMultiViewerDelayedDepartureLeavesFreshReader(t *testing.T) {
	start := time.Now().Add(-time.Second)
	at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
	var e viewerEvidence
	e.record(1, at(1), true)
	e.record(2, at(1), true)
	e.record(0, at(3), true)
	if !e.preserve(1, at(2), true, at(3)) || !e.preserve(2, at(4), true, at(3)) {
		t.Fatal("delayed stop used a newer reader despite another known owner")
	}
	if e.preserve(0, at(5), true, at(3)) {
		t.Fatal("newer reader protected a second departure")
	}
}

func TestMultiViewerDelayedStopAfterNewerDeparture(t *testing.T) {
	for _, anonymous := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_anonymous_play=%t", anonymous), func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/late-stop.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(1), true, false, 0, 1)
			if anonymous {
				ps.confirmSource(at(3), true, false, 0, 0)
			}
			ps.confirmSource(at(4), true, false, 0, 2)
			if stop := ps.stopViewerWebhook(ps.Path, at(5), 2); !stop.IsZero() {
				t.Fatal("newer viewer removed an earlier active owner")
			}
			stop := ps.stopViewerWebhook(ps.Path, at(2), 1)
			if stop.IsZero() != anonymous || ps.GetStatus() != anonymous {
				t.Fatal("late stop confused a historical play with a surviving anonymous play")
			}
			if anonymous && ps.stopViewerWebhook(ps.Path, at(6), 0).IsZero() {
				t.Fatal("anonymous viewer could not stop")
			}
		})
	}
}

func TestMultiViewerAnonymousDepartureBeforeDelayedStop(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		first, second, refresh uint64
	}{
		{"anonymous play", 1, 2, 0},
		{"refreshed viewer first", 2, 1, 2},
		{"refreshed viewer second", 1, 2, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ps := &PlaybackState{Path: "/test/anonymous-stop.mkv"}
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			ps.confirmSource(at(1), true, false, 0, tt.first)
			ps.confirmSource(at(2), true, false, 0, tt.second)
			ps.confirmSource(at(4), true, false, 0, tt.refresh)
			if !ps.stopViewerWebhook(ps.Path, at(5), 0).IsZero() || !ps.GetStatus() {
				t.Fatal("first anonymous stop ended both owners")
			}
			if ps.stopViewerWebhook(ps.Path, at(3), 1).IsZero() || ps.GetStatus() {
				t.Fatal("a departed viewer vetoed the final stop")
			}
		})
	}
}
