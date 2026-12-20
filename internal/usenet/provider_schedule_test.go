package usenet

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/javi11/nntppool/v5"
)

func TestProviderGatePlaybackOrderAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &Provider{
			lifetime: t.Context(), connections: 3,
			active: make(map[string]bool), changed: make(chan struct{}),
		}
		type result struct {
			id  string
			err error
		}
		results := make(chan result, 5)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, _, err := p.acquire(ctx, "import-active@test", nntppool.LaneNormal); err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.acquire(ctx, "play-active@test", nntppool.LanePriority); err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.acquire(ctx, "play-other@test", nntppool.LanePriority); err != nil {
			t.Fatal(err)
		}
		wait := func(ctx context.Context, id string, lane nntppool.Lane) {
			go func() {
				_, _, err := p.acquire(ctx, id, lane)
				results <- result{id, err}
			}()
			synctest.Wait()
		}
		wait(ctx, "import-next@test", nntppool.LaneNormal)
		cancelled, stop := context.WithCancel(ctx)
		wait(cancelled, "play-cancelled@test", nntppool.LanePriority)
		wait(ctx, "play-first@test", nntppool.LanePriority)
		wait(ctx, "play-second@test", nntppool.LanePriority)
		stop()
		synctest.Wait()
		if got := <-results; got.id != "play-cancelled@test" || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancelled waiter: %+v", got)
		}
		wantNext := func(want string) {
			synctest.Wait()
			select {
			case got := <-results:
				if got.id != want || got.err != nil {
					t.Fatalf("next = %+v, want %s", got, want)
				}
			default:
				t.Fatalf("no waiter acquired the slot, want %s", want)
			}
		}
		p.release("play-active@test", nntppool.LanePriority)
		wantNext("play-first@test")
		p.release("play-other@test", nntppool.LanePriority)
		wantNext("play-second@test")
		p.release("import-active@test", nntppool.LaneNormal)
		wantNext("import-next@test")
		p.release("play-first@test", nntppool.LanePriority)
		p.release("play-second@test", nntppool.LanePriority)
		p.release("import-next@test", nntppool.LaneNormal)
	})
}
