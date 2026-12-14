package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSubtitlePassCensusWaitsAndPublishesOnlyWhenQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		original := f.deps.inventory
		var walks atomic.Int32
		entered, next, scanned, publish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		f.deps.inventory = func(ctx context.Context, source string, limit int, prio [][32]byte, check func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
			if walks.Add(1) == 1 {
				return original(ctx, source, limit, prio, check)
			}
			close(entered)
			select {
			case <-next:
			case <-ctx.Done():
				return nil, subtitlePassCensus{}, ctx.Err()
			}
			if err := check(); err != nil {
				return nil, subtitlePassCensus{}, err
			}
			close(scanned)
			select {
			case <-publish:
				return original(ctx, source, limit, prio, check)
			case <-ctx.Done():
				return nil, subtitlePassCensus{}, ctx.Err()
			}
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		old := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		p.schedule.importing.enter()
		fresh := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry, ID: old}).ID
		waitUntil(t, "import admission before walk", func() bool {
			return p.status().Scheduling.Waiting == "import"
		})
		time.Sleep(subtitlePassScanLimit + time.Second)
		if walks.Load() != 1 {
			t.Fatal("census began during an import or ran its timeout while waiting")
		}
		p.schedule.importing.leave()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("census did not start after import")
		}

		p.schedule.foreground.enter()
		close(next)
		waitUntil(t, "playback yield during walk", func() bool {
			return p.status().Scheduling.Waiting == "playback"
		})
		time.Sleep(subtitlePassScanLimit + time.Second)
		select {
		case <-scanned:
			t.Fatal("census advanced during playback")
		default:
		}
		p.schedule.foreground.leave()
		select {
		case <-scanned:
		case <-time.After(3 * time.Second):
			t.Fatal("census failed to continue after playback")
		}

		p.schedule.importing.enter()
		close(publish)
		waitUntil(t, "import gate before publication", func() bool {
			return p.status().Scheduling.Waiting == "import"
		})
		head, _, err := p.store.load(t.Context())
		if err != nil || head.ID != old {
			t.Fatalf("census replaced the old manifest during import: id=%q err=%v", head.ID, err)
		}
		p.schedule.importing.leave()
		if status := awaitPass(t, p, subtitlePassComplete); status.ID != fresh || walks.Load() != 2 {
			t.Fatalf("census restarted or failed to publish after the quiet period: walks=%d status=%+v", walks.Load(), status)
		}
	})
}

func TestSubtitlePassCensusStopDuringInitialWaitKeepsPreviousManifest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		old := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		p.schedule.foreground.enter()
		defer p.schedule.foreground.leave()
		started := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry, ID: old})
		waitUntil(t, "initial walk waiting", func() bool {
			return p.status().Scheduling.Waiting == "playback"
		})
		if _, err := p.command(subtitlePassRequest{Action: "pause", ID: started.ID}); !errors.Is(err, errSubtitlePassConflict) {
			t.Fatalf("pause accepted before a resumable snapshot existed: %v", err)
		}
		passCommand(t, p, subtitlePassRequest{Action: "stop", ID: started.ID})
		if status := awaitPass(t, p, subtitlePassComplete); status.ID != old || status.Cursor != 1 {
			t.Fatalf("stop while waiting replaced old snapshot: %+v", status)
		}
	})
}

func TestSubtitlePassRestoreCensusYieldsAndPauseCancelsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		first := f.open(t)
		id := passCommand(t, first, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, first, subtitlePassComplete)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}

		entered, next := make(chan int, 2), make(chan struct{})
		var walks atomic.Int32
		original := f.deps.inventory
		f.deps.inventory = func(ctx context.Context, source string, limit int, prio [][32]byte, check func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
			count := int(walks.Add(1))
			entered <- count
			select {
			case <-next:
			case <-ctx.Done():
				return nil, subtitlePassCensus{}, ctx.Err()
			}
			if err := check(); err != nil {
				return nil, subtitlePassCensus{}, err
			}
			return original(ctx, source, limit, prio, check)
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		p.schedule.importing.enter()
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		waitUntil(t, "import admission before restore", func() bool {
			return p.status().Scheduling.Waiting == "import"
		})
		if walks.Load() != 0 {
			t.Fatal("restore began during import")
		}
		p.schedule.importing.leave()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("restore did not start")
		}
		p.schedule.foreground.enter()
		next <- struct{}{}
		waitUntil(t, "playback yield during restore", func() bool {
			return p.status().Scheduling.Waiting == "playback"
		})
		passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
		if status := awaitPass(t, p, subtitlePassPaused); status.ID != id || status.Cursor != 0 ||
			status.Reason != "operator_pause" || p.items != nil {
			t.Fatalf("pause during restore did not keep checkpoint and discard incomplete index: %+v", status)
		}
		p.schedule.foreground.leave()
		passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id})
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("restore did not start after explicit resume")
		}
		p.schedule.importing.enter()
		next <- struct{}{}
		waitUntil(t, "import yield during resumed restore", func() bool {
			return p.status().Scheduling.Waiting == "import"
		})
		p.schedule.importing.leave()
		if status := awaitPass(t, p, subtitlePassComplete); status.ID != id || status.Cursor != 1 || walks.Load() != 2 {
			t.Fatalf("resumed restore lost its iterator or failed to publish: walks=%d status=%+v", walks.Load(), status)
		}
	})
}

func TestSubtitlePassCensusRetainsActiveDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &subtitlePass{}
		gate := newSubtitlePassCensusGate(p, t.Context())
		time.Sleep(subtitlePassScanLimit)
		if err := gate.progress(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("active scan deadline did not expire: %v", err)
		}
	})
}

func TestSubtitlePassCensusSortChecksProgressBeforeItCompletes(t *testing.T) {
	items := make([]subtitlePassItem, 2048)
	for i := range items {
		items[i].key.fileID = len(items) - i
	}
	checks, comparisons := 0, 0
	err := sortSubtitlePassItems(items, func() error {
		checks++
		if checks == 2 {
			if comparisons == 0 || comparisons >= len(items)-1 {
				t.Errorf("sort did not check during the first batch of comparisons: %d", comparisons)
			}
			return context.Canceled
		}
		return nil
	}, func(i, j int) bool {
		comparisons++
		return items[i].key.fileID < items[j].key.fileID
	})
	if !errors.Is(err, context.Canceled) || checks != 2 {
		t.Fatalf("sort did not surface cancellation during comparisons: checks=%d err=%v", checks, err)
	}
}
