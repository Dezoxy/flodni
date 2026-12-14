package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func TestSubtitlePassDefersPersistentLifecycleContention(t *testing.T) {
	for _, tc := range []struct {
		name      string
		debit     bool
		calls     int
		tries     int
		backoffs  int64
		wantSweep int
	}{
		{name: "before grant each sweep", calls: 6, backoffs: 4, wantSweep: 1},
		{name: "after both grants", debit: true, calls: 2, tries: 2, backoffs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := subtitlePassFixture(t, 1, 0)
				var calls atomic.Int32
				f.deps.peers = func(_ context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
					calls.Add(1)
					if tc.debit {
						if err := controls.reserve(4, false, 0, false); err != nil {
							return nil, subtitlePeerAttempt{}, err
						}
					}
					return nil, subtitlePeerAttempt{}, torr.ErrTorrentLifecycleBusy
				}
				p := f.open(t)
				p.schedule = newSubtitlePassSchedule()
				id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
				awaitPass(t, p, subtitlePassComplete)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
				awaitPass(t, p, subtitlePassComplete)
				passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 12})
				p.mu.Lock()
				job := p.active
				p.mu.Unlock()
				if job != nil {
					select {
					case <-job.done:
					case <-time.After(7 * subtitlePassRetryDelay):
						t.Fatalf("contention did not finish in either sweep: %+v", p.status())
					}
				}
				got := p.status()
				if got.State != subtitlePassComplete || got.Cursor != 1 || got.Sweep != tc.wantSweep || int(calls.Load()) != tc.calls ||
					got.Tries != tc.tries || got.Charged != int64(tc.tries*4) || got.Spent != got.Charged ||
					got.Observed != 0 || got.Unknown != 0 || got.InFlight || got.Ready != 0 ||
					got.Scheduling.Waits["engine_busy"] != tc.backoffs ||
					got.ByKind["movies"].Outcomes["engine_deferred"] != 1 {
					t.Fatalf("contention was not deferred with bounded retries: calls=%d status=%+v", calls.Load(), got)
				}
			})
		})
	}
}
