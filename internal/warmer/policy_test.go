package warmer

import (
	"context"
	"sync"
	"testing"
	"time"

	"flodni/internal/warmup"
)

func TestColdPolicySkipsAddCatchupAndNext(t *testing.T) {
	cold, cancel := context.WithCancel(context.Background())
	cancel()
	e := newEnv(t, func(d *Deps) {
		d.WarmContext = func(hash string) context.Context {
			if hash == "cold" {
				return cold
			}
			return context.Background()
		}
	})
	e.set(func() {
		e.live = false
		e.wakeHook = func(string) { e.set(func() { e.live = true }) }
	})
	e.w.Add("COLD", []File{f(1), f(2)})
	if n := e.w.AddCatchup("cold", []File{f(1)}); n != 0 {
		t.Fatalf("queued %d catch-up files for the cold pack", n)
	}
	if e.w.AddNext("cold", f(1), nil) {
		t.Fatal("queued cold next episode")
	}
	e.w.Add("normal", []File{f(1), f(2)})
	e.until("the other pack to finish", func() bool { return e.nRecs() == 2 })
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.queued) != 2 || len(e.wakes) != 1 || e.wakes[0] != "normal" || len(e.reqs) != 2 {
		t.Fatalf("queued=%v wakes=%v fills=%d", e.queued, e.wakes, len(e.reqs))
	}
}

func TestMarkAddedMakesARemovedReleaseEligibleForFutureWarmWork(t *testing.T) {
	e := newEnv(t, nil)
	e.w.Cancel("pack")
	e.w.MarkAdded("PACK")
	if n := e.w.Stats().QueueFiles; n != 0 {
		t.Fatalf("marking the release as filed queued %d files", n)
	}
	if n := e.w.AddCatchup("pack", []File{f(1)}); n != 1 {
		t.Fatalf("catch-up admitted %d files of the refiled release", n)
	}
}

func TestColdPolicyCancelsRunningAndQueuedWorkWithoutCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	e := newEnv(t, func(d *Deps) {
		d.Workers = 1
		d.WarmContext = func(hash string) context.Context {
			if hash != "pack" {
				return context.Background()
			}
			mu.Lock()
			defer mu.Unlock()
			return ctx
		}
	})
	started, proceed := make(chan struct{}), make(chan struct{})
	e.set(func() {
		e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
			if call != 1 {
				return warmup.FillResult{AlreadyWarm: true}, nil
			}
			close(started)
			<-proceed
			if !req.Stop() {
				t.Error("stale fill continued after cold then normal")
			}
			return warmup.FillResult{}, warmup.ErrStopped
		}
	})
	e.w.Add("pack", []File{f(1), f(2)})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("fill did not start")
	}
	e.w.Add("pack", []File{f(3)})
	cancel()
	e.w.DiscardBlocked("pack")
	if n := e.w.Stats().QueueFiles; n != 0 {
		t.Errorf("cold pack left %d files in the queue", n)
	}
	mu.Lock()
	ctx = context.Background()
	mu.Unlock()
	close(proceed)
	e.w.Add("pack", []File{f(4)})
	e.until("only newly scheduled work to record an outcome", func() bool { return e.nRecs() == 1 })
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.reqs) != 2 || e.reqs[1].Key.FileIdx != 4 || len(e.removed) != 0 || e.w.Stats().Fills[OutcomeFailed] != 0 {
		t.Fatalf("fills=%+v cleanup=%v", e.reqs, e.removed)
	}
}

func TestColdPolicyStopsActiveWakeBeforeFill(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	e := newEnv(t, func(d *Deps) {
		d.WarmContext = func(string) context.Context { return ctx }
		d.Live = func(string) bool { return false }
		d.WakeStored = func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			close(stopped)
			return ctx.Err()
		}
	})
	e.w.Add("pack", []File{f(1)})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("wake did not start")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("wake did not stop after the policy changed")
	}
	e.until("warmer to drain", e.w.Idle)
	if e.nFills() != 0 || e.fills(OutcomeWakeError) != 0 {
		t.Fatalf("cancelled wake filled %d caches or counted %d errors", e.nFills(), e.fills(OutcomeWakeError))
	}
}

func TestColdPolicyCancelsCacheRetryAcrossAQuickTransition(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	e := newEnv(t, func(d *Deps) {
		d.RetryDelays = []time.Duration{25 * time.Millisecond}
		d.WarmContext = func(string) context.Context {
			mu.Lock()
			defer mu.Unlock()
			return ctx
		}
	})
	e.set(func() {
		e.fill = func(int, warmup.FillRequest) (warmup.FillResult, error) {
			return warmup.FillResult{}, warmup.ErrEvicted
		}
	})
	e.w.Add("pack", []File{f(1)})
	e.until("lost outcome", func() bool { return e.nRecs() == 1 })
	cancel()
	e.w.DiscardBlocked("pack")
	mu.Lock()
	ctx = context.Background()
	mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if n := e.nFills(); n != 1 {
		t.Fatalf("got %d fills, a stale retry was revived", n)
	}
	if st := e.w.Stats(); st.RetriesScheduled != 1 || st.RetriesStarted != 0 || st.RetriesExhausted != 0 {
		t.Errorf("cancelled retry: %+v", st)
	}
}

func TestColdPolicyInvalidatesQueuedNextForEitherRelease(t *testing.T) {
	for _, blocked := range []string{"source", "destination"} {
		t.Run(blocked, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e := newEnv(t, nil)
			started, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			e.set(func() {
				e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
					if req.Key.Hash == "blocker" {
						close(started)
						<-proceed
					} else {
						t.Errorf("stale next episode touched the cache: %v", req.Key)
					}
					return warmup.FillResult{AlreadyWarm: true}, nil
				}
			})
			if !e.w.AddNext("blocker", f(1), nil) {
				t.Fatal("could not queue blocker")
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("blocker did not start")
			}
			source, destination := context.Background(), context.Background()
			if blocked == "source" {
				source = ctx
			} else {
				destination = ctx
			}
			if !e.w.AddNext("destination", f(1), func() { close(done) }, source, destination) {
				t.Fatal("could not queue next episode")
			}
			cancel()
			close(proceed)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("invalidated next episode did not release its show")
			}
		})
	}
}
