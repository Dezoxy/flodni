package warmer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/warmup"
)

func TestMemoryPressureDefersOrdinaryQueueAndResumesAfterPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pressure, playback atomic.Bool
		pressure.Store(true)
		e := newEnv(t, func(d *Deps) {
			d.MemoryPressure, d.PlaybackOpen = pressure.Load, playback.Load
			d.Workers, d.MaxQueued, d.ResumePoll = 1, 3, time.Second
		})
		e.set(func() { e.live = false })
		if e.w.Idle() {
			t.Fatal("catch-up feeder can start under pressure")
		}
		e.w.Add("add", []File{f(1)})
		if e.w.AddCatchup("catchup", []File{f(2)}) != 1 || e.w.RetryFile("manual", f(3), true) != "" {
			t.Fatal("deferred jobs were refused")
		}
		synctest.Wait()
		if e.w.RetryFile("extra", f(4), true) != "warmup_queue_full" {
			t.Fatal("deferred work bypassed the queue limit")
		}
		if st := e.w.Stats(); st.Paused || st.QueueFiles != 3 || e.w.Filling() || e.nFills()+e.nWakes() != 0 {
			t.Fatal("pressure claimed playback, took a job or touched the engine")
		}
		pressure.Store(false)
		time.Sleep(time.Second)
		synctest.Wait()
		playback.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !e.w.Stats().Paused || e.nFills()+e.nWakes() != 0 {
			t.Fatal("playback did not keep the queue paused")
		}
		pressure.Store(true)
		playback.Store(false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if e.w.Stats().Paused || e.nFills()+e.nWakes() != 0 {
			t.Fatal("memory-only pause was lost or counted as playback")
		}
		pressure.Store(false)
		time.Sleep(time.Second)
		synctest.Wait()
		if e.nWakes() != 0 {
			t.Fatal("one clear poll resumed work")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if e.nRecs() != 3 || e.nWakes() != 3 || !e.w.Idle() {
			t.Fatal("queue did not drain once both conditions cleared")
		}
		for _, trigger := range []string{Trigger, TriggerCatchup, TriggerManual} {
			if e.w.Stats().ByTrigger[trigger].Fills[OutcomeWarmed] != 1 {
				t.Errorf("missing completed fill for %s", trigger)
			}
		}
	})
}

func TestMemoryPressureRequeuesInterruptedFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pressure atomic.Bool
		e := newEnv(t, func(d *Deps) {
			d.MemoryPressure = pressure.Load
			d.Workers = 1
		})
		e.set(func() {
			e.delivery = func(call int) time.Time {
				if call == 1 {
					return t20
				}
				return time.Time{}
			}
			e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
				if call == 1 {
					pressure.Store(true)
					e.w.Add("pack", []File{f(1)}) // duplicate while the attempt is in flight
					if !req.Stop() {
						t.Error("active fill ignored pressure")
					}
					return warmup.FillResult{HeadBytes: 4}, warmup.ErrStopped
				}
				return warmup.FillResult{HeadBytes: 6}, nil
			}
		})
		e.w.Add("pack", []File{f(1), f(2)})
		synctest.Wait()
		if st := e.w.Stats(); st.QueueFiles != 2 || st.HeadBytes != 4 || st.Paused || e.nRecs() != 0 ||
			e.w.FileProtected(warmup.FileKey{Hash: "pack", FileIdx: 1}) {
			t.Fatal("pressure lost the queue, recorded an outcome or retained protection")
		}
		for _, outcome := range Outcomes {
			if e.fills(outcome) != 0 {
				t.Fatalf("interruption counted %s", outcome)
			}
		}
		pressure.Store(false)
		time.Sleep(2 * e.w.d.ResumePoll)
		synctest.Wait()
		if e.nRecs() != 2 || e.w.Stats().HeadBytes != 16 || e.fills(OutcomeWarmed) != 1 || e.fills(OutcomePresent) != 1 {
			t.Fatal("resumed fill lost its tally or delivery")
		}
		for _, u := range e.recs {
			if u.Key.FileIdx == 1 && (!u.DeliveredAt.Equal(t20) || !u.ClearQueued) {
				t.Fatal("earlier delivery did not survive the merge")
			}
		}
	})
}

func TestMemoryPressureRecheckedAroundWake(t *testing.T) {
	for _, next := range []bool{false, true} {
		name := "catchup"
		if next {
			name = "next"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var pressure atomic.Bool
				e := newEnv(t, func(d *Deps) { d.MemoryPressure = pressure.Load })
				e.set(func() {
					e.live = false
					e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
						if call == 1 {
							pressure.Store(true)
						}
						return warmup.FillResult{}, nil
					}
					e.wakeHook = func(string) {
						e.set(func() { e.live = true })
						pressure.Store(true)
					}
				})
				if next {
					e.w.AddNext("pack", f(1), nil)
				} else {
					e.w.AddCatchup("pack", []File{f(1)})
				}
				synctest.Wait()
				if e.nFills() != 1 || e.nWakes() != 0 || e.nRecs() != 0 {
					t.Fatal("pressure during room check did not defer wake")
				}
				pressure.Store(false)
				time.Sleep(2 * e.w.d.ResumePoll)
				synctest.Wait()
				if e.nWakes() != 1 || e.nFills() != 2 || e.nRecs() != 0 {
					t.Fatal("pressure during wake did not defer fill")
				}
				pressure.Store(false)
				time.Sleep(2 * e.w.d.ResumePoll)
				synctest.Wait()
				if e.nWakes() != 1 || e.nRecs() != 1 || e.w.NextBusy() || !e.w.Idle() {
					t.Fatal("deferred wake did not resume exactly once")
				}
			})
		})
	}
}

func TestMemoryPressureNextResumesDuringPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pressure atomic.Bool
		var done atomic.Int32
		pressure.Store(true)
		e := newEnv(t, func(d *Deps) {
			d.MemoryPressure = pressure.Load
			d.PlaybackOpen = func() bool { return true }
		})
		e.set(func() {
			e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
				if req.RoomOnly {
					return warmup.FillResult{}, nil
				}
				if call == 2 {
					pressure.Store(true)
					if !req.Stop() {
						t.Error("next fill did not yield to pressure")
					}
					return warmup.FillResult{HeadBytes: 4}, warmup.ErrStopped
				}
				if req.Stop() {
					t.Error("playback stopped next fill")
				}
				return warmup.FillResult{AlreadyWarm: true}, nil
			}
		})
		if !e.w.AddNext("pack", f(2), func() { done.Add(1) }) {
			t.Fatal("next request refused")
		}
		synctest.Wait()
		key := warmup.FileKey{Hash: "pack", FileIdx: 2}
		if e.nFills() != 0 || !e.w.NextBusy() || e.w.FileProtected(key) {
			t.Fatal("next request started or disappeared under pressure")
		}
		pressure.Store(false)
		time.Sleep(2 * e.w.d.ResumePoll)
		synctest.Wait()
		if e.nFills() != 2 || e.nRecs() != 0 || e.w.FileProtected(key) || done.Load() != 0 || e.w.Stats().QueueFiles != 0 {
			t.Fatal("interrupted next fill retained protection, completed early or joined the normal queue")
		}
		pressure.Store(false)
		time.Sleep(2 * e.w.d.ResumePoll)
		synctest.Wait()
		if e.nRecs() != 1 || !e.rec(0).DeliveredAt.Equal(t20) || done.Load() != 1 || e.w.NextBusy() || e.w.FileProtected(key) {
			t.Fatal("next worker lost delivery, finalizer or protection cleanup")
		}
	})
}

func TestMemoryPressureCancellation(t *testing.T) {
	for _, mode := range []string{"remove", "policy", "disable", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var pressure atomic.Bool
				var done atomic.Int32
				pressure.Store(true)
				shutdown := make(chan struct{})
				stop := sync.OnceFunc(func() { close(shutdown) })
				defer stop()
				guard, cancel := context.WithCancel(t.Context())
				defer cancel()
				e := newEnv(t, func(d *Deps) {
					d.Stop = shutdown
					d.MemoryPressure = pressure.Load
					d.ResumePoll = time.Hour
				})
				e.set(func() { e.live = false })
				e.w.AddCatchup("pack", []File{f(1)}, guard)
				e.w.AddNext("pack", f(2), func() { done.Add(1) }, guard)
				synctest.Wait()
				want := int32(1)
				switch mode {
				case "remove":
					e.w.Cancel("pack")
					e.w.MarkAdded("pack")
				case "policy":
					cancel()
					e.w.DiscardBlocked("pack")
				case "disable":
					e.set(func() { e.enabled = false })
				case "shutdown":
					for i := range nextQueueMax {
						if !e.w.AddNext("extra", f(i+3), func() { done.Add(1) }) {
							t.Fatal("queue refused work early")
						}
						want++
					}
					if e.w.AddNext("extra", f(100), nil) {
						t.Fatal("next queue grew past its bound")
					}
					stop()
				}
				if mode != "shutdown" {
					time.Sleep(time.Hour)
				}
				synctest.Wait()
				if done.Load() != want || e.w.NextBusy() || e.w.FileProtected(warmup.FileKey{Hash: "pack", FileIdx: 2}) {
					t.Fatal("next completion or protection leaked")
				}
				pressure.Store(false)
				time.Sleep(2 * time.Hour)
				synctest.Wait()
				if e.nFills()+e.nRecs()+e.nWakes() != 0 {
					t.Fatal("stale work ran after pressure cleared")
				}
			})
		})
	}
}

func TestMemoryPressureNextRetriesOnlyARealPressureStop(t *testing.T) {
	for _, mode := range []string{"unset", "clear", "disabled", "transient"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var pressure atomic.Bool
				var done atomic.Int32
				e := newEnv(t, func(d *Deps) {
					if mode != "unset" {
						d.MemoryPressure = pressure.Load
					}
				})
				e.set(func() {
					e.fill = func(call int, req warmup.FillRequest) (warmup.FillResult, error) {
						if req.RoomOnly || call > 2 {
							return warmup.FillResult{}, nil
						}
						if mode == "disabled" || mode == "transient" {
							e.set(func() { e.enabled = mode != "disabled" })
							pressure.Store(mode == "transient")
							if !req.Stop() {
								t.Error("stop not observed")
							}
							pressure.Store(false)
							e.set(func() { e.enabled = true })
						}
						return warmup.FillResult{}, warmup.ErrStopped
					}
				})
				if !e.w.AddNext("pack", f(1), func() { done.Add(1) }, nil) {
					t.Fatal("next request refused")
				}
				synctest.Wait()
				time.Sleep(3 * e.w.d.ResumePoll)
				synctest.Wait()
				want := 0
				if mode == "transient" {
					want = 1
				}
				if e.nRecs() != want || e.nFills() != 2+2*want || done.Load() != 1 || e.w.NextBusy() {
					t.Fatal("wrong continuation after stop")
				}
			})
		})
	}
}

func TestMemoryPressureNextAdmissionDuringShutdown(t *testing.T) {
	if new(Warmer).AddNext("pack", f(1), nil) {
		t.Fatal("uninitialized queue took a next fill")
	}
	synctest.Test(t, func(t *testing.T) {
		shutdown := make(chan struct{})
		stop := sync.OnceFunc(func() { close(shutdown) })
		defer stop()
		e := newEnv(t, func(d *Deps) { d.Stop = shutdown })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if e.w.AddNext("pack", f(1), nil, ctx) {
			t.Fatal("cancelled policy took a next fill")
		}
		stop()
		if e.w.AddNext("pack", f(1), nil) {
			t.Error("accepted a request after shutdown signal")
		}
		synctest.Wait()
		if e.w.AddNext("pack", f(1), nil) || e.w.NextBusy() {
			t.Fatal("closed queue took work")
		}
	})
}

func TestMemoryPressureSweepsCancelledNextBehindLiveJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pressure atomic.Bool
		var skipped atomic.Int32
		pressure.Store(true)
		shutdown := make(chan struct{})
		stop := sync.OnceFunc(func() { close(shutdown) })
		defer stop()
		e := newEnv(t, func(d *Deps) {
			d.Stop = shutdown
			d.MemoryPressure = pressure.Load
			d.PolicySkipped = func(trigger string, n int) {
				if trigger != TriggerNext || n != 1 {
					t.Error("wrong policy skip")
				}
				skipped.Add(1)
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var done [nextQueueMax + 3]atomic.Int32
		add := func(i int, guard context.Context) bool {
			return e.w.AddNext(string(rune('a'+i)), f(i+1), func() {
				e.w.Stats() // callbacks must run outside the queue lock
				done[i].Add(1)
			}, guard)
		}
		if !add(0, nil) {
			t.Fatal("first next request refused")
		}
		synctest.Wait()
		for i := 1; i <= nextQueueMax; i++ {
			guard := context.Background()
			if i == 1 {
				guard = ctx
			}
			if !add(i, guard) {
				t.Fatal("queue full early")
			}
		}
		cancel()
		e.w.Cancel("d")
		e.w.MarkAdded("d")
		time.Sleep(e.w.d.ResumePoll)
		synctest.Wait()
		if done[1].Load() != 1 || done[3].Load() != 1 || skipped.Load() != 1 || e.w.nextWork.Load() != nextQueueMax-1 {
			t.Fatal("cancelled next requests behind a waiting show retained admission or callbacks")
		}
		if !add(nextQueueMax+1, nil) || !add(nextQueueMax+2, nil) || e.w.AddNext("full", f(1), nil) {
			t.Fatal("sweep did not recover exactly the two cancelled slots")
		}
		time.Sleep(3 * e.w.d.ResumePoll)
		synctest.Wait()
		if e.nFills()+e.nWakes()+e.nRecs() != 0 || done[0].Load() != 0 {
			t.Fatal("sweep ran deferred work")
		}
		pressure.Store(false)
		time.Sleep(e.w.d.ResumePoll)
		synctest.Wait()
		want := []int{1, 3, 5, 6, 7, 8, 9, 10, 11}
		if e.nRecs() != len(want) {
			t.Fatalf("got %d next records", e.nRecs())
		}
		for i, id := range want {
			if e.rec(i).Key.FileIdx != id {
				t.Fatal("sweep changed live queue order")
			}
		}
		stop()
		synctest.Wait()
		for i := range done {
			if done[i].Load() != 1 {
				t.Errorf("next job %d completed %d times", i, done[i].Load())
			}
		}
		if e.w.NextBusy() || skipped.Load() != 1 {
			t.Fatal("stale accounting after shutdown")
		}
	})
}
