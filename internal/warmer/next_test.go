package warmer

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/warmup"
)

// The next-episode fill (roadmap step 23, opt-in): it runs while a playback is open,
// never evicts, and leaves the catch-up flag alone.

func nextFills(e *env, outcome string) int64 {
	return e.w.Stats().ByTrigger[TriggerNext].Fills[outcome]
}

func TestAddNextFillsDuringAPlaybackAndNeverEvicts(t *testing.T) {
	e := newEnv(t, func(d *Deps) {
		d.CatchupEvictNeverPlayed = func() bool { return true }
		d.CatchupEverPlayed = func(warmup.FileKey) bool { return true }
	})
	e.set(func() { e.openFn = func() bool { return true } }) // a playback is open throughout
	var done atomic.Int32
	if !e.w.AddNext("AA", f(2), func() { done.Add(1) }) {
		t.Fatal("AddNext refused with the switch on")
	}
	e.until("the fill", func() bool { return done.Load() == 1 })
	e.mu.Lock()
	defer e.mu.Unlock()
	var real []warmup.FillRequest
	for _, r := range e.reqs {
		if r.Policy != warmup.EvictNone || r.Trigger != TriggerNext {
			t.Fatalf("policy = %v, trigger = %q, want EvictNone and next", r.Policy, r.Trigger)
		}
		if !r.RoomOnly {
			real = append(real, r)
		}
	}
	if len(real) != 1 || real[0].Key != (warmup.FileKey{Hash: "aa", FileIdx: 2}) {
		t.Fatalf("fills = %+v, want one for aa/2", e.reqs)
	}
	if got := nextFills(e, OutcomeWarmed); got != 1 {
		t.Fatalf("next warmed = %d, want 1", got)
	}
	if got := e.w.Stats().ByTrigger[Trigger].Fills[OutcomeWarmed]; got != 0 {
		t.Fatalf("an add counter moved: %d", got)
	}
}

func TestAddNextWithNoRoomFillsNothingAndLeavesTheCatchupFlag(t *testing.T) {
	e := newEnv(t, nil)
	e.set(func() {
		e.fill = func(_ int, req warmup.FillRequest) (warmup.FillResult, error) {
			return warmup.FillResult{}, warmup.ErrNoRoom
		}
	})
	var done atomic.Int32
	e.w.AddNext("aa", f(2), func() { done.Add(1) })
	e.until("the attempt", func() bool { return done.Load() == 1 })
	if got := nextFills(e, OutcomeNoRoom); got != 1 {
		t.Fatalf("next no_room = %d, want 1", got)
	}
	if e.w.NoRoom() {
		t.Fatal("a next-episode fill raised the catch-up no-room flag")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.reqs {
		if !r.RoomOnly {
			t.Fatalf("a fill ran with no room: %+v", r)
		}
	}
	if len(e.wakes) != 0 {
		t.Fatal("a torrent was woken for a fill with no room")
	}
}

func TestAddNextIsRefusedWithTheSwitchOff(t *testing.T) {
	e := newEnv(t, nil)
	e.set(func() { e.enabled = false })
	called := false
	if e.w.AddNext("aa", f(2), func() { called = true }) {
		t.Fatal("AddNext took a file with the switch off")
	}
	e.quiet(0, 0)
	if called {
		t.Fatal("done ran for a refused file")
	}
	var nilW *Warmer
	if nilW.AddNext("aa", f(2), nil) || nilW.NextBusy() || !nilW.Idle() {
		t.Fatal("a nil warmer took a file")
	}
}

func TestNextBusyIncludesQueuedAndRunningWhileNormalWarmerIsIdle(t *testing.T) {
	e := newEnv(t, nil)
	block, entered := make(chan struct{}), make(chan struct{}, 2)
	release := sync.OnceFunc(func() { close(block) })
	t.Cleanup(release)
	e.set(func() {
		e.fill = func(_ int, req warmup.FillRequest) (warmup.FillResult, error) {
			if !req.RoomOnly {
				entered <- struct{}{}
				<-block
			}
			return warmup.FillResult{}, nil
		}
	})
	if !e.w.AddNext("aa", f(2), nil) || !e.w.AddNext("bb", f(3), nil) {
		t.Fatal("next worker did not accept both tasks")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("next worker did not start")
	}
	if got := e.w.nextWork.Load(); got != 2 || !e.w.NextBusy() || !e.w.Idle() {
		t.Fatalf("next activity did not report both requests independently: count=%d", got)
	}
	release()
	e.until("the end of next work", func() bool { return !e.w.NextBusy() })
}

func TestAddNextIsNotRetriedAfterACacheFailure(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.RetryDelays = []time.Duration{time.Millisecond} })
	e.set(func() {
		e.fill = func(_ int, req warmup.FillRequest) (warmup.FillResult, error) {
			if req.RoomOnly {
				return warmup.FillResult{}, nil
			}
			return warmup.FillResult{}, errors.New("disk full")
		}
	})
	var done atomic.Int32
	e.w.AddNext("aa", f(2), func() { done.Add(1) })
	e.until("the attempt", func() bool { return done.Load() == 1 })
	if got := nextFills(e, OutcomeWriteFailed); got != 1 {
		t.Fatalf("write_failed = %d, want 1", got)
	}
	time.Sleep(40 * time.Millisecond)
	if got := e.w.Stats().QueueFiles; got != 0 {
		t.Fatalf("a failed next-episode fill was queued again: %d files", got)
	}
}

func TestNextWithdrawQueuedWhileFilling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shutdown := make(chan struct{})
		defer close(shutdown)
		e := newEnv(t, func(d *Deps) { d.Stop = shutdown })
		resume := make(chan struct{})
		e.set(func() {
			e.fill = func(_ int, req warmup.FillRequest) (warmup.FillResult, error) {
				if req.Key.FileIdx == 1 && !req.RoomOnly {
					<-resume
				}
				return warmup.FillResult{AlreadyWarm: req.RoomOnly && req.Key.FileIdx != 1}, nil
			}
		})
		var done [nextQueueMax + 2]atomic.Int32
		add := func(i int, ticket *NextTicket) bool {
			return e.w.AddNextGuarded("pack", f(i+1), ticket, func() {
				e.w.Stats()
				done[i].Add(1)
			})
		}
		active, obsolete := NewNextTicket(), NewNextTicket()
		if !add(0, active) {
			t.Fatal("first fill refused")
		}
		synctest.Wait()
		if active.Withdraw() || !add(1, obsolete) {
			t.Fatal("active fill withdrawn or second refused")
		}
		for i := 2; i <= nextQueueMax; i++ {
			if !add(i, nil) {
				t.Fatal("queue full early")
			}
		}
		if !obsolete.Withdraw() {
			t.Fatal("queued job already dispatched")
		}
		e.w.DiscardWithdrawnNext()
		if done[1].Load() != 1 || add(1, obsolete) || !add(nextQueueMax+1, nil) || add(1, nil) {
			t.Fatal("withdrawal did not release exactly one slot")
		}
		close(resume)
		synctest.Wait()
		if e.w.NextBusy() || e.nRecs() != nextQueueMax+1 {
			t.Fatal("lost unrelated work")
		}
		for i := range done {
			if done[i].Load() != 1 {
				t.Fatal("wrong callback count")
			}
		}
		for i := range e.nRecs() {
			if e.rec(i).Key.FileIdx == 2 {
				t.Fatal("recorded obsolete work")
			}
		}
	})
}

func TestNextWithdrawUnderPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shutdown := make(chan struct{})
		defer close(shutdown)
		var pressure atomic.Bool
		pressure.Store(true)
		e := newEnv(t, func(d *Deps) {
			d.Stop = shutdown
			d.MemoryPressure = pressure.Load
			d.ResumePoll = time.Hour
		})
		ticket := NewNextTicket()
		var done atomic.Int32
		if !e.w.AddNextGuarded("pack", f(1), ticket, func() { done.Add(1) }) {
			t.Fatal("next refused")
		}
		if e.w.AddCatchup("pack", []File{f(1)}) != 1 || e.w.RetryFile("pack", f(2), true) != "" {
			t.Fatal("ordinary jobs refused")
		}
		synctest.Wait()
		if !ticket.Withdraw() {
			t.Fatal("pressure wait counted as active")
		}
		synctest.Wait()
		if e.w.NextBusy() || done.Load() != 1 || e.nWakes()+e.nFills()+e.nRecs() != 0 {
			t.Fatal("waiting job survived")
		}
		if e.w.Stats().QueueFiles != 2 {
			t.Fatal("withdrawal dropped unrelated work")
		}
		pressure.Store(false)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if e.nRecs() != 2 || done.Load() != 1 {
			t.Fatal("ordinary requests did not survive")
		}
		for _, trigger := range []string{TriggerManual, TriggerCatchup} {
			if e.w.Stats().ByTrigger[trigger].Fills[OutcomeWarmed] != 1 {
				t.Fatalf("lost %s fill", trigger)
			}
		}
	})
}
