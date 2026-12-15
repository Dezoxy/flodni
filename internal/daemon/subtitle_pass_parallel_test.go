package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func TestSubtitlePassParallelDifferentSourcesAndDurablePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 0, 3)
		f.items[1].key.hash = f.items[0].key.hash
		f.items[1].digest, _ = subtitlePlanKeyDigest(f.items[1].key)
		started := make(chan int, 8)
		cancelled := make(chan int, 8)
		secondDone := make(chan struct{})
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(10, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			started <- key.fileID
			if key == f.items[2].key {
				select {
				case <-secondDone:
					return nil, subtitlePeerAttempt{Observed: 13, Issued: true}, nil
				case <-ctx.Done():
				}
			} else {
				<-ctx.Done()
			}
			cancelled <- key.fileID
			return nil, subtitlePeerAttempt{Observed: 12, Issued: true}, ctx.Err()
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 128 << 20})
		synctest.Wait()
		if len(started) != 2 {
			passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
			awaitPass(t, p, subtitlePassPaused)
			t.Fatalf("want two concurrent unrelated attempts, got %d", len(started))
		}
		a, b := <-started, <-started
		if a+b != 4 {
			t.Fatalf("attempts were %d and %d, want 1 and 3", a, b)
		}
		close(secondDone)
		synctest.Wait()
		if st := p.status(); st.Cursor != 0 || st.Spent != 23 || st.Charged != 20 || st.Observed != 13 {
			t.Fatalf("out-of-order completion advanced cursor or lost settlement: %+v", st)
		}
		passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
		st := awaitPass(t, p, subtitlePassPaused)
		if len(cancelled) != 1 || <-cancelled != 1 || st.Cursor != 0 || st.Spent != 25 || st.Charged != 20 ||
			st.Observed != 25 || st.Unknown != 0 || st.InFlight {
			t.Fatalf("pause did not settle outstanding debit: %+v", st)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		lookup := f.deps.lookup
		f.deps.lookup = func(ctx context.Context, key subtitleFileKey) (*mkvfilter.Projection, bool, error) {
			if key == f.items[2].key {
				t.Error("resumed pass revisited a settled-ahead row")
			}
			return lookup(ctx, key)
		}
		f.deps.peers = func(_ context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(10, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			return nil, subtitlePeerAttempt{Observed: 10, Issued: true}, nil
		}
		reopened := f.open(t)
		reopened.schedule = newSubtitlePassSchedule()
		got := reopened.status()
		if got.Cursor != 0 || got.Spent != 25 || got.Charged != 20 || got.Observed != 25 || got.Unknown != 0 || got.InFlight {
			t.Fatalf("restart lost paused checkpoint: %+v", got)
		}
		passCommand(t, reopened, subtitlePassRequest{Action: "resume", ID: id})
		if got := awaitPass(t, reopened, subtitlePassComplete); got.ID != id || got.Cursor != 3 ||
			got.Spent != 45 || got.Charged != 40 || got.Observed != 45 || got.Tries != 4 || got.ByKind["tv"].Outcomes["peers"] != 3 ||
			got.Unknown != 0 || got.InFlight {
			t.Fatalf("same-ID resume re-debited settled work or lost progress: %+v", got)
		}
	})
}

func TestSubtitlePassParallelSharesWakeSpacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 2, 0)
		wakes := make(chan time.Time, 2)
		f.deps.live = func(string) bool { return false }
		f.deps.peers = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(10, true, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			err := controls.wake(ctx, func(context.Context) (<-chan struct{}, error) {
				wakes <- time.Now()
				closed := make(chan struct{})
				close(closed)
				return closed, nil
			})
			return nil, subtitlePeerAttempt{Observed: 10, Issued: err == nil}, err
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 128 << 20})
		got := awaitPass(t, p, subtitlePassComplete)
		if len(wakes) != 2 || got.Tries != 2 || got.Charged != 20 {
			t.Fatalf("two serially paced activations should each reserve exactly once: %+v", got)
		}
		first, second := <-wakes, <-wakes
		if second.Sub(first) < subtitlePassWakeSpacing {
			t.Fatalf("parallel wakes separated by %v; want at least %v", second.Sub(first), subtitlePassWakeSpacing)
		}
	})
}

func TestSubtitlePassParallelWaitsForSecondPieceWithinChargedAttempt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second time.Duration
	}{
		{name: "both immediate"},
		{name: "first grant staggered", first: 2 * time.Second},
		{name: "second grant staggered", second: 3 * time.Second},
		{name: "slow first response", second: 12 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const piece = 16 << 20
				f := subtitlePassFixture(t, 2, 0)
				arrivals := make(chan int, 8)
				second := make(chan struct{})
				f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
					if tc.first != 0 && key.fileID == 1 {
						time.Sleep(tc.first)
					}
					if err := controls.reserve(piece, false, 0, false); err != nil {
						return nil, subtitlePeerAttempt{}, err
					}
					arrivals <- key.fileID
					attempt := subtitlePeerAttempt{Observed: piece, Issued: true}
					select {
					case <-second:
					case <-ctx.Done():
						return nil, attempt, ctx.Err()
					}
					if tc.second != 0 && key.fileID == 1 {
						time.Sleep(tc.second)
					}
					if err := controls.reserve(piece, false, piece, false); err != nil {
						return nil, attempt, err
					}
					attempt.Observed = 2 * piece
					return nil, attempt, nil
				}
				p := f.open(t)
				p.schedule = newSubtitlePassSchedule()
				id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
				awaitPass(t, p, subtitlePassComplete)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
				awaitPass(t, p, subtitlePassComplete)
				start := time.Now()
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 256 << 20})
				for range 2 {
					select {
					case <-arrivals:
					case <-time.After(4 * time.Second):
						close(second)
						t.Fatal("two lanes did not share the initial grant burst")
					}
				}
				close(second)
				done := p.status()
				for done.State == subtitlePassRunning && time.Since(start) < 25*time.Second {
					time.Sleep(10 * time.Millisecond)
					done = p.status()
				}
				if elapsed := time.Since(start); elapsed < (4*piece-subtitleLocalPieceBytes)*time.Second/subtitlePassPieceRate {
					t.Fatalf("second grants exceeded the shared burst/rate over %v", elapsed)
				}
				if done.State != subtitlePassComplete || done.Tries != 2 || done.Ready != 2 || done.Charged != 4*piece ||
					done.Observed != 4*piece || done.Spent != 4*piece || done.Unknown != 0 {
					t.Fatalf("token wait must stay within the original charged attempts: %+v", done)
				}
			})
		})
	}
}

func TestSubtitlePassParallelMeterLossOverridesEarlierStorageFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 2, 0)
		bothCharged := make(chan struct{}, 2)
		failStorage := make(chan struct{})
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(4, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			bothCharged <- struct{}{}
			if key == f.items[0].key {
				<-failStorage
				return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, subtitlePassStorageUnavailable
			}
			<-ctx.Done()
			return nil, subtitlePeerAttempt{Observed: 2, Unknown: true, Issued: true}, ctx.Err()
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 128 << 20})
		synctest.Wait()
		close(failStorage)
		if len(bothCharged) != 2 {
			t.Fatalf("want two reservations before failure, got %d", len(bothCharged))
		}
		st := awaitPass(t, p, subtitlePassPaused)
		if st.Reason != "metering_unknown" || st.Unknown != 1 || st.InFlight || st.Charged != 8 || st.Observed != 6 || st.Spent != 8 {
			t.Fatalf("cleanup meter loss did not take precedence while preserving both debits: %+v", st)
		}
	})
}

func TestSubtitlePassParallelPressureInterruptsPieceRateQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const piece = 16 << 20
		f := subtitlePassFixture(t, 2, 0)
		bothCharged := make(chan struct{}, 2)
		requestSecond := make(chan struct{})
		results := make(chan error, 2)
		f.deps.peers = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(piece, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			bothCharged <- struct{}{}
			<-requestSecond
			err := controls.reserve(piece, false, piece, false)
			results <- err
			return nil, subtitlePeerAttempt{Observed: piece, Issued: true}, err
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		prior := activeSubtitlePassSchedule.Swap(p.schedule)
		t.Cleanup(func() { activeSubtitlePassSchedule.CompareAndSwap(p.schedule, prior) })
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 128 << 20})
		synctest.Wait()
		close(requestSecond)
		if len(bothCharged) != 2 {
			t.Fatalf("want both initial grants, got %d", len(bothCharged))
		}
		synctest.Wait()
		if len(results) != 0 {
			t.Fatal("second grant issued before tokens refilled")
		}
		start := time.Now()
		release := beginSubtitlePassImport()
		defer release()
		for range 2 {
			select {
			case err := <-results:
				if err == nil {
					t.Fatal("second grant issued during import pressure")
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatal("piece queue did not release promptly on import pressure")
			}
		}
		if elapsed := time.Since(start); elapsed >= subtitlePassWaitPoll {
			t.Fatalf("piece queue canceled in %v, want notification before polling", elapsed)
		}
		passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
		st := awaitPass(t, p, subtitlePassPaused)
		if st.InFlight || st.Tries != 2 || st.Charged != 2*piece || st.Observed != 2*piece || st.Spent != 2*piece {
			t.Fatalf("queue cancellation failed to settle initial reservations: %+v", st)
		}
	})
}

func TestSubtitlePassParallelResamplesMeterAfterTokenWait(t *testing.T) {
	for _, loss := range []bool{false, true} {
		name := "overage"
		if loss {
			name = "lost-meter"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const piece = 16 << 20
				f := subtitlePassFixture(t, 2, 0)
				arrivals := make(chan struct{}, 2)
				second, release := make(chan struct{}), make(chan struct{})
				outcome := make(chan error, 1)
				var changed atomic.Bool
				f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
					if err := controls.reserve(piece, false, 0, false); err != nil {
						return nil, subtitlePeerAttempt{}, err
					}
					arrivals <- struct{}{}
					if key == f.items[1].key {
						select {
						case <-ctx.Done():
						case <-release:
						}
						return nil, subtitlePeerAttempt{Observed: piece, Issued: true}, ctx.Err()
					}
					<-second
					sample := func() (int64, bool) {
						if !changed.Load() {
							return piece, false
						}
						if loss {
							return piece, true
						}
						return 3 * piece, false
					}
					err := controls.reserveMetered(piece, false, sample)
					outcome <- err
					observed, unknown := sample()
					return nil, subtitlePeerAttempt{Observed: observed, Unknown: unknown, Issued: true}, err
				}
				p := f.open(t)
				p.schedule = newSubtitlePassSchedule()
				id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
				awaitPass(t, p, subtitlePassComplete)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
				awaitPass(t, p, subtitlePassComplete)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 4 * piece})
				synctest.Wait()
				close(second)
				if len(arrivals) != 2 {
					close(release)
					t.Fatalf("want two reservations, got %d", len(arrivals))
				}
				synctest.Wait()
				if len(outcome) != 0 {
					t.Fatal("second request did not wait for tokens")
				}
				changed.Store(true)
				var err error
				select {
				case err = <-outcome:
				case <-time.After(5 * time.Second):
					t.Fatal("rate wait did not re-sample")
				}
				close(release)
				wantErr, state := error(errSubtitlePassBudget), subtitlePassComplete
				if loss {
					wantErr, state = subtitlePassMeterUnknown, subtitlePassPaused
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("stale meter granted a piece or wrong error: %v", err)
				}
				if st := awaitPass(t, p, state); st.Charged != 2*piece || st.Tries != 2 || st.InFlight {
					t.Fatalf("post-wait rejection changed grants: %+v", st)
				}
			})
		})
	}
}

func TestSubtitlePassParallelChargedLaneMayUseKnownRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const piece = 16 << 20
		f := subtitlePassFixture(t, 2, 0)
		bothCharged := make(chan struct{}, 2)
		second := make(chan struct{})
		outcome := make(chan error, 1)
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(piece, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			bothCharged <- struct{}{}
			if key == f.items[1].key {
				select {
				case <-second:
				case <-ctx.Done():
				}
				return nil, subtitlePeerAttempt{Observed: piece, Issued: true}, ctx.Err()
			}
			for len(bothCharged) < 2 {
				select {
				case <-time.After(time.Millisecond):
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{Observed: piece, Issued: true}, ctx.Err()
				}
			}
			err := controls.reserve(piece, false, piece+(4<<20), false)
			outcome <- err
			close(second)
			return nil, subtitlePeerAttempt{Observed: piece + (4 << 20), Issued: true}, err
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 4 * piece})
		select {
		case err := <-outcome:
			if err != nil {
				t.Fatalf("charged attempt was blocked by the sibling's hypothetical piece: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("charged attempt did not proceed")
		}
		if st := awaitPass(t, p, subtitlePassComplete); st.Tries != 2 || st.Ready != 2 || st.Charged != 3*piece {
			t.Fatalf("wrong budget or attempts after final settlement: %+v", st)
		}
	})
}

func TestSubtitlePeerPassMeterCallbackReadsLiveCounterWithoutIssuingDemand(t *testing.T) {
	var trace []string
	reader, source := testPeerPlanReader(t, &trace)
	reader.source, reader.started, reader.measured, reader.before = source, true, true, 10
	source.rx = 14
	reader.controls.reserve = func(int64, bool, int64, bool) error {
		t.Fatal("reader used a fixed meter sample")
		return nil
	}
	reader.controls.reserveMetered = func(_ int64, _ bool, sample func() (int64, bool)) error {
		if observed, unknown := sample(); observed != 4 || unknown {
			t.Fatalf("initial sample: %d %v", observed, unknown)
		}
		source.rx = 18
		if observed, unknown := sample(); observed != 8 || unknown {
			t.Fatalf("later sample: %d %v", observed, unknown)
		}
		source.meter = false
		if _, unknown := sample(); !unknown {
			t.Fatal("callback ignored loss of the source meter")
		}
		return subtitlePassMeterUnknown
	}
	piece := &subtitlePeerPiece{}
	if err := reader.fetchPiece(make([]byte, testPeerPieceBytes), 0, testPeerPieceBytes, piece); !errors.Is(err, subtitlePassMeterUnknown) ||
		piece.requested || len(trace) != 0 {
		t.Fatalf("rejected reservation issued demand: requested=%t trace=%v err=%v", piece.requested, trace, err)
	}
}

func TestSubtitlePassParallelWakeReleaseDoesNotWaitForReadCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 2, 0)
		wakeHeld, releaseWake, finishFirstRead := make(chan struct{}), make(chan struct{}), make(chan struct{})
		secondEntered, secondAttempt, retrySecond := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
		secondWake := make(chan time.Time, 2)
		secondResult := make(chan error, 2)
		firstWake := make(chan time.Time, 1)
		f.deps.live = func(string) bool { return false }
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			first := key == f.items[0].key
			if first {
				select {
				case <-secondEntered:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
			} else {
				select {
				case secondEntered <- struct{}{}:
				default:
				}
				select {
				case <-wakeHeld:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
				select {
				case secondAttempt <- struct{}{}:
				default:
				}
				select {
				case <-retrySecond:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
			}
			if err := controls.reserve(10, true, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			err := controls.wake(ctx, func(ctx context.Context) (<-chan struct{}, error) {
				if first {
					firstWake <- time.Now()
					close(wakeHeld)
					select {
					case <-releaseWake:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				} else {
					secondWake <- time.Now()
				}
				closed := make(chan struct{})
				close(closed)
				return closed, nil
			})
			if !first && err == nil {
				select {
				case <-time.After(18 * time.Second):
				case <-ctx.Done():
					err = ctx.Err()
				}
				secondResult <- err
			}
			if first && err == nil {
				select {
				case <-finishFirstRead:
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			return nil, subtitlePeerAttempt{Observed: 10, Issued: err == nil}, err
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 128 << 20})
		finishFirst := sync.OnceFunc(func() { close(finishFirstRead) })
		defer finishFirst()
		select {
		case <-secondAttempt:
		case <-time.After(time.Second):
			t.Fatal("second lane did not reach activation admission")
		}
		close(retrySecond)
		synctest.Wait()
		close(releaseWake)
		start := <-firstWake
		select {
		case second := <-secondWake:
			if delay := second.Sub(start); delay != subtitlePassWakeSpacing {
				t.Fatalf("second wake after %v; want %v", delay, subtitlePassWakeSpacing)
			}
		case <-time.After(subtitlePassWakeSpacing + time.Second):
			t.Fatal("second lane waited for the first read to finish after the wake slot was released")
		}
		finishFirst()
		select {
		case err := <-secondResult:
			if err != nil {
				t.Fatalf("healthy 18s first response timed out after admission wait: %v", err)
			}
		case <-time.After(19 * time.Second):
			t.Fatal("second lane did not finish its first response")
		}
		if st := awaitPass(t, p, subtitlePassComplete); st.Tries != 2 || st.Ready != 2 || st.Charged != 20 {
			t.Fatalf("cold wake contention spent an extra attempt: %+v", st)
		}
	})
}
