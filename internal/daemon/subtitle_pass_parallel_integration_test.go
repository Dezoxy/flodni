package daemon

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func startParallelIntegrationPass(t *testing.T, f *subtitlePassTestFixture) (*subtitlePass, string) {
	t.Helper()
	p := f.open(t)
	p.schedule = newSubtitlePassSchedule()
	before := activeSubtitlePassSchedule.Swap(p.schedule)
	t.Cleanup(func() { activeSubtitlePassSchedule.CompareAndSwap(p.schedule, before) })
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	awaitPass(t, p, subtitlePassComplete)
	return p, id
}

func awaitParallelIntegrationEvent(t *testing.T, event <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(8 * time.Second):
		t.Fatalf("did not observe %s", what)
	}
}

func TestSubtitlePassParallelMixedPackKeepsSingleSourceOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pack = 13
		f := subtitlePassFixture(t, 0, pack+1)
		hash := f.items[0].key.hash
		for i := range pack {
			f.items[i].key.hash = hash
			f.items[i].digest, _ = subtitlePlanKeyDigest(f.items[i].key)
		}
		packFirst, otherReady := make(chan struct{}), make(chan struct{})
		var packActive atomic.Int32
		var callsMu sync.Mutex
		var calls []int
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(4, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			if key.hash != hash {
				select {
				case <-packFirst:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
				close(otherReady)
				return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, nil
			}
			if packActive.Add(1) != 1 {
				t.Error("overlapping demand for the same torrent")
			}
			defer packActive.Add(-1)
			callsMu.Lock()
			calls = append(calls, key.fileID)
			attempt := len(calls)
			callsMu.Unlock()
			if attempt == 1 {
				close(packFirst)
				select {
				case <-otherReady:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
			}
			if attempt <= 2 {
				return nil, subtitlePeerAttempt{Issued: true}, torr.ErrStoredPieceUnavailable
			}
			return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, nil
		}
		p, id := startParallelIntegrationPass(t, f)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 1 << 30})
		awaitParallelIntegrationEvent(t, otherReady, "unrelated torrent overlapping the first pack episode")
		s := awaitPass(t, p, subtitlePassComplete)
		want := []int{1, 2}
		for index := pack; index > 0; index-- {
			want = append(want, index)
		}
		callsMu.Lock()
		inOrder := slices.Equal(calls, want)
		callsMu.Unlock()
		if !inOrder || s.Ready != pack+1 || s.Sweep != 1 || s.Tries != pack+3 ||
			s.Charged != 4*(pack+3) || s.Observed != 4*(pack+1) || s.Scheduling.SourceDeferred != pack-2 {
			t.Fatalf("unexpected silent-pack deferral or reverse retry: order=%t status=%+v", inOrder, s)
		}
	})
}

func TestSubtitlePassParallelPressureCancelsEveryLaneBeforeSteadyWork(t *testing.T) {
	for _, pressure := range []string{"import", "seek"} {
		t.Run(pressure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const rows = 8
				f := subtitlePassFixture(t, rows, 0)
				var viewing atomic.Bool
				f.deps.steady, f.deps.busy = viewing.Load, viewing.Load
				initial, canceled, steady := make(chan struct{}, rows), make(chan struct{}, rows), make(chan struct{}, rows)
				releaseSteady := make(chan struct{})
				var wave atomic.Int32
				f.deps.peers = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
					if wave.Load() == 0 {
						initial <- struct{}{}
						<-ctx.Done()
						canceled <- struct{}{}
						return nil, subtitlePeerAttempt{}, ctx.Err()
					}
					steady <- struct{}{}
					select {
					case <-releaseSteady:
					case <-ctx.Done():
						return nil, subtitlePeerAttempt{}, ctx.Err()
					}
					if err := controls.reserve(4, false, 0, false); err != nil {
						return nil, subtitlePeerAttempt{}, err
					}
					return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, nil
				}
				p, id := startParallelIntegrationPass(t, f)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 1 << 30})
				awaitParallelIntegrationEvent(t, initial, "first idle lane")
				awaitParallelIntegrationEvent(t, initial, "second idle lane")
				synctest.Wait()
				// Include any additional idle lanes if the configured bound grows.
				lanes := 2 + len(initial)
				if lanes > subtitlePassWorkerLimit {
					t.Fatalf("idle workers=%d exceeds limit=%d", lanes, subtitlePassWorkerLimit)
				}
				start := time.Now()
				var release func()
				if pressure == "import" {
					release = beginSubtitlePassImport()
				} else {
					noteSubtitlePassPressure()
					release = func() {}
				}
				for range lanes {
					awaitParallelIntegrationEvent(t, canceled, "an idle lane canceled by pressure")
				}
				if time.Since(start) >= subtitleWarmPoll {
					t.Fatal("parallel foreground cancellation waited for polling")
				}
				viewing.Store(true)
				wave.Store(1)
				synctest.Wait()
				if len(steady) != 0 {
					t.Fatal("fresh work started during foreground pressure")
				}
				release()
				awaitParallelIntegrationEvent(t, steady, "first steady playback lane")
				synctest.Wait()
				if len(steady) != 0 {
					t.Fatal("steady playback admitted a second lane")
				}
				close(releaseSteady)
				if s := awaitPass(t, p, subtitlePassComplete); s.Ready != rows || s.Tries != rows || s.Charged != 4*rows {
					t.Fatalf("incorrect resumed progress/accounting: %+v", s)
				}
			})
		})
	}
}

func TestSubtitlePassParallelKnownOverageBlocksAnotherGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const piece = 16 << 20
		const budget = (4*subtitlePassWorkerLimit + 2) * piece
		f := subtitlePassFixture(t, 2, 0)
		initial := make(chan struct{}, 2)
		firstFinal, nextGrant := make(chan struct{}), make(chan struct{})
		grantErr := make(chan error, 1)
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(piece, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			initial <- struct{}{}
			if key.fileID == 1 {
				select {
				case <-firstFinal:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
				return nil, subtitlePeerAttempt{Observed: budget - piece, Issued: true}, nil
			}
			select {
			case <-nextGrant:
			case <-ctx.Done():
				return nil, subtitlePeerAttempt{}, ctx.Err()
			}
			err := controls.reserve(piece, false, piece, false)
			grantErr <- err
			return nil, subtitlePeerAttempt{Observed: piece, Issued: true}, err
		}
		p, id := startParallelIntegrationPass(t, f)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: budget})
		awaitParallelIntegrationEvent(t, initial, "first charged reservation")
		awaitParallelIntegrationEvent(t, initial, "second charged reservation")
		close(firstFinal)
		waitUntil(t, "known excess accounted before next grant", func() bool {
			s := p.status()
			return s.Observed == budget-piece && s.Spent == budget
		})
		close(nextGrant)
		select {
		case err := <-grantErr:
			if !errors.Is(err, errSubtitlePassBudget) {
				t.Fatalf("grant admitted after known overage exhausted budget: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("second lane did not reject further grant")
		}
		s := awaitPass(t, p, subtitlePassComplete)
		if s.Charged != 2*piece || s.Observed != budget || s.Spent != budget ||
			s.Tries != 2 || s.Unknown != 0 {
			t.Fatalf("incorrect merged budget counters: %+v", s)
		}
	})
}

func TestSubtitlePassParallelUnknownCancelsPeerAndKeepsKnownSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 2, 0)
		bothCharged, loseMeter := make(chan struct{}, 2), make(chan struct{})
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if err := controls.reserve(4, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			bothCharged <- struct{}{}
			if key.fileID == 1 {
				select {
				case <-loseMeter:
				case <-ctx.Done():
					return nil, subtitlePeerAttempt{}, ctx.Err()
				}
				return nil, subtitlePeerAttempt{Unknown: true, Issued: true}, torr.ErrStoredPieceUnavailable
			}
			<-ctx.Done()
			return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, ctx.Err()
		}
		p, id := startParallelIntegrationPass(t, f)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 1 << 30})
		awaitParallelIntegrationEvent(t, bothCharged, "first attempt awaiting valid metering")
		awaitParallelIntegrationEvent(t, bothCharged, "second attempt awaiting valid metering")
		close(loseMeter)
		s := awaitPass(t, p, subtitlePassPaused)
		if s.Reason != "metering_unknown" || s.InFlight || s.Unknown != 1 || s.Cursor != 0 ||
			s.Charged != 8 || s.Observed != 4 || s.Spent != 8 || s.Tries != 2 {
			t.Fatalf("meter loss dropped a valid concurrent settlement or debit: %+v", s)
		}
	})
}
