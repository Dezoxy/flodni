package warmer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/warmup"
)

type addFillCall struct {
	key  warmup.FileKey
	size int64
	path string
}

func TestAfterAddFillRunsOnlyForRecordedSuccessfulAdds(t *testing.T) {
	calls := make(chan addFillCall, 8)
	var e *env
	e = newEnv(t, func(d *Deps) {
		d.Workers = 1
		d.AfterAddFill = func(key warmup.FileKey, size int64, path string, stop func() bool) {
			if e.nRecs() == 0 || !e.w.recMu.TryLock() {
				t.Error("follow-up ran before the record or under its lock")
			} else {
				e.w.recMu.Unlock()
			}
			if stop() {
				t.Error("successful add follow-up was already stopped")
			}
			calls <- addFillCall{key, size, path}
		}
	})
	e.set(func() {
		e.fill = func(_ int, req warmup.FillRequest) (warmup.FillResult, error) {
			switch req.Key.FileIdx {
			case 1:
				return warmup.FillResult{AlreadyWarm: true}, nil
			case 2:
				return warmup.FillResult{}, errDisk
			default:
				return warmup.FillResult{HeadBytes: 4}, nil
			}
		}
	})
	e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/a.mkv"}, {Index: 2, Size: 123, Path: "movies/b.mkv"}, f(3)})
	select {
	case call := <-calls:
		if call != (addFillCall{key: warmup.FileKey{Hash: "aa", FileIdx: 1}, size: 123, path: "movies/a.mkv"}) {
			t.Fatalf("follow-up = %+v", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing follow-up for already-warm add")
	}
	e.w.AddCatchup("bb", []File{{Index: 4, Size: 123, Path: "movies/c.mkv"}})
	if reason := e.w.RetryFile("cc", File{Index: 5, Size: 123, Path: "movies/d.mkv"}, true); reason != "" {
		t.Fatal(reason)
	}
	if !e.w.AddNext("dd", File{Index: 6, Size: 123, Path: "movies/e.mkv"}, nil) {
		t.Fatal("next-episode fixture was not enqueued")
	}
	e.until("the warm records", func() bool { return e.nRecs() == 6 })
	e.until("the warmer to finish", e.w.Idle)
	select {
	case call := <-calls:
		t.Fatalf("unexpected follow-up: %+v", call)
	default:
	}
}

func TestAfterAddFillPreservesPathWhenAPausedAddMergesWithCatchup(t *testing.T) {
	calls := make(chan string, 1)
	e := newEnv(t, func(d *Deps) {
		d.Workers = 1
		d.AfterAddFill = func(_ warmup.FileKey, _ int64, path string, _ func() bool) {
			calls <- path
		}
	})
	var open atomic.Bool
	e.set(func() {
		e.openFn = open.Load
		e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
			if call == 1 {
				return stoppable(req)
			}
			return warmup.FillResult{HeadBytes: 4}, nil
		}
	})
	e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/keep.mkv"}})
	e.until("the add to start", func() bool { return e.nFills() == 1 })
	e.w.AddCatchup("aa", []File{{Index: 1, Size: 123}})
	open.Store(true)
	e.until("the paused job to requeue", func() bool {
		e.w.mu.Lock()
		defer e.w.mu.Unlock()
		return e.w.paused && e.w.running["aa"] == nil && e.w.queued == 1
	})
	open.Store(false)
	select {
	case got := <-calls:
		if got != "movies/keep.mkv" || e.nFills() != 2 {
			t.Fatalf("follow-up path=%q after %d fills", got, e.nFills())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resumed add follow-up did not run")
	}
}

func TestAfterAddFillPanicKeepsTheSuccessAndOtherFiles(t *testing.T) {
	var seen atomic.Int32
	e := newEnv(t, func(d *Deps) {
		d.Workers = 1
		d.AfterAddFill = func(key warmup.FileKey, _ int64, _ string, _ func() bool) {
			seen.Add(1)
			if key.FileIdx == 1 {
				panic("test follow-up")
			}
		}
	})
	e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/a.mkv"}, {Index: 2, Size: 123, Path: "movies/b.mkv"}})
	e.until("the warmer to finish", e.w.Idle)
	if seen.Load() != 2 || e.nRecs() != 2 || e.fills(OutcomeWarmed) != 2 {
		t.Fatalf("callbacks=%d records=%d warmed=%d", seen.Load(), e.nRecs(), e.fills(OutcomeWarmed))
	}
}

func TestAfterAddFillStopFollowsWarmContextRemovalPlaybackAndShutdown(t *testing.T) {
	for _, name := range []string{"policy", "removal", "playback", "shutdown"} {
		t.Run(name, func(t *testing.T) {
			policy, cancel := context.WithCancel(t.Context())
			defer cancel()
			shutdown := make(chan struct{})
			var shutdownOnce sync.Once
			closeShutdown := func() { shutdownOnce.Do(func() { close(shutdown) }) }
			defer closeShutdown()
			stops := make(chan func() bool, 1)
			release := make(chan struct{})
			defer close(release)
			e := newEnv(t, func(d *Deps) {
				d.Workers, d.Stop = 1, shutdown
				d.WarmContext = func(string) context.Context { return policy }
				d.AfterAddFill = func(_ warmup.FileKey, _ int64, _ string, stop func() bool) {
					stops <- stop
					<-release
				}
			})
			e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/a.mkv"}})
			select {
			case stop := <-stops:
				if stop() {
					t.Fatal("active follow-up would stop")
				}
				switch name {
				case "policy":
					cancel()
				case "removal":
					e.w.Cancel("aa") // must not wait on the paused callback
				case "playback":
					e.set(func() { e.openFn = func() bool { return true } })
				case "shutdown":
					closeShutdown()
				}
				if !stop() {
					t.Fatal("follow-up did not observe stop")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("follow-up did not start")
			}
		})
	}
}

func TestAfterAddFillPreservesPathThroughQueueMergeAndRetry(t *testing.T) {
	calls := make(chan string, 2)
	e := newEnv(t, func(d *Deps) {
		d.Workers = 1
		d.RetryDelays = []time.Duration{5 * time.Millisecond}
		d.AfterAddFill = func(_ warmup.FileKey, _ int64, path string, _ func() bool) {
			calls <- path
		}
	})
	var open atomic.Bool
	open.Store(true)
	e.set(func() {
		e.openFn = open.Load
		e.fill = func(call int, _ warmup.FillRequest) (warmup.FillResult, error) {
			if call == 1 {
				return warmup.FillResult{}, errDisk
			}
			return warmup.FillResult{HeadBytes: 4}, nil
		}
	})
	e.w.AddCatchup("aa", []File{{Index: 1, Size: 123, Path: "movies/ignored.mkv"}})
	e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/old.mkv"}})
	e.w.Add("aa", []File{{Index: 1, Size: 123, Path: "movies/current.mkv"}})
	e.w.Add("aa", []File{{Index: 1, Size: 123}})
	open.Store(false)
	select {
	case got := <-calls:
		if got != "movies/current.mkv" || e.nFills() != 2 {
			t.Fatalf("follow-up path=%q after %d fills", got, e.nFills())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retry follow-up did not run")
	}
}
