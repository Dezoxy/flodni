package daemon

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func TestSubtitlePassScheduleWaitsForTokensBeforeItemDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSubtitlePassSchedule()
		if err := s.permitPiece(subtitleLocalPieceBytes, false); err != nil {
			t.Fatal(err)
		}
		if err := s.permitPiece(1, false); !errors.Is(err, errSubtitlePassWaitRate) {
			t.Fatalf("permit after using full burst: %v", err)
		}
		now := time.Now()
		if err := s.wait(t.Context(), subtitleLocalPieceBytes, false, 0, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(now); elapsed != 8*time.Second {
			t.Fatalf("waiting before attempt = %v", elapsed)
		}
		if err := s.permitPiece(4<<20, false); err != nil {
			t.Fatal(err)
		}
		if balance := int(s.piece.Tokens()); balance != subtitleLocalPieceBytes-(4<<20) {
			t.Fatalf("wait consumed unused tokens: balance=%d", balance)
		}
		status := s.status()
		if status.Waiting != "" || status.Waits["piece_rate"] != 1 || status.WaitMS["piece_rate"] != 8_000 {
			t.Fatalf("rate wait accounting: %+v", status)
		}
	})
}

func TestSubtitlePassSchedulePacesAndCapsNewGenerations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSubtitlePassSchedule()
		admit := func() error { return nil }
		start := time.Now()
		var closed [subtitlePassLiveLimit]chan struct{}
		for i := range closed {
			closed[i] = make(chan struct{})
			if err := s.wait(t.Context(), 1, true, 0, admit); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed != time.Duration(i)*subtitlePassWakeSpacing {
				t.Fatalf("new activation %d admitted at %v", i, elapsed)
			}
			if err := s.activate(t.Context(), func(context.Context) (<-chan struct{}, error) {
				// Engine creation can win a race with caller cancellation.
				return closed[i], context.Canceled
			}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
		time.Sleep(subtitlePassWakeSpacing)
		if err := s.permitPiece(1, true); !errors.Is(err, errSubtitlePassWaitWake) {
			t.Fatalf("sixth live activation was admitted: %v", err)
		}
		if err := s.permitPiece(1, false); err != nil {
			t.Fatalf("existing live generation was gated behind activations: %v", err)
		}
		go func() {
			time.Sleep(2 * subtitlePassWaitPoll)
			close(closed[0])
		}()
		if err := s.wait(t.Context(), 1, true, 0, admit); err != nil {
			t.Fatal(err)
		}
		if status := s.status(); status.Activations != subtitlePassLiveLimit || status.Waits["live_limit"] != 1 {
			t.Fatalf("wake accounting: %+v", status)
		}
	})
}

func TestSubtitlePassScheduledImportYieldsAndResumesWithoutLosingCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		before := activeSubtitlePassSchedule.Swap(p.schedule)
		t.Cleanup(func() { activeSubtitlePassSchedule.CompareAndSwap(p.schedule, before) })
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		end := beginSubtitlePassImport()
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		waitUntil(t, "import preemption", func() bool {
			status := p.status()
			return status.Scheduling.Waiting == "import" && status.Cursor == 0
		})
		end()
		status := awaitPass(t, p, subtitlePassComplete)
		if status.Cursor != 1 || status.Scheduling.Waits["import"] != 1 ||
			status.Scheduling.WaitMS["import"] < subtitlePassQuiet.Milliseconds() {
			t.Fatalf("import did not preserve cursor and quiet interval: %+v", status)
		}
	})
}

func TestSubtitlePassForegroundPreemptsAnInFlightItem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		var block atomic.Bool
		entered := make(chan struct{})
		f.deps.local = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
			if block.Load() {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, nil
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		before := activeSubtitlePassSchedule.Swap(p.schedule)
		t.Cleanup(func() { activeSubtitlePassSchedule.CompareAndSwap(p.schedule, before) })
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		block.Store(true)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		<-entered
		activity := beginSubtitlePassForeground()
		now := time.Now()
		waitUntil(t, "foreground preemption", func() bool {
			s := p.status()
			return s.State == subtitlePassRunning && s.Cursor == 0 && s.Ready == 0 &&
				s.Scheduling.Waiting == "playback"
		})
		if delay := time.Since(now); delay >= subtitleWarmPoll {
			t.Errorf("foreground notification took %v, want less than watcher poll", delay)
		}
		block.Store(false)
		activity.leave()
		if s := awaitPass(t, p, subtitlePassComplete); !s.LocalDone || s.Ready != 1 || s.Cursor != 1 {
			t.Fatalf("interrupted preparation did not resume: %+v", s)
		}
	})
}

func TestSubtitlePassScheduledRetryDefersSilentPackOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 0, 6)
		hash := f.items[0].key.hash
		for i := range f.items {
			f.items[i].key.hash = hash
			f.items[i].digest, _ = subtitlePlanKeyDigest(f.items[i].key)
		}
		var attempts atomic.Int64
		f.deps.peers = func(_ context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if key.fileID == 3 || key.fileID == 4 {
				t.Errorf("deferred episode %d made a network request", key.fileID)
			}
			if err := controls.reserve(4, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			attempts.Add(1)
			return nil, subtitlePeerAttempt{Issued: true, UsedLive: true}, context.DeadlineExceeded
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 50})
		status := awaitPass(t, p, subtitlePassComplete)
		if status.Cursor != 6 || status.Sweep != 1 || status.Tries != 4 || status.Spent != 16 || attempts.Load() != 4 ||
			status.ByKind["tv"].Outcomes["peer_unavailable"] != 4 || status.ByKind["tv"].Outcomes["source_deferred"] != 2 ||
			status.Scheduling.Timeouts != 4 || status.Scheduling.Existing != 4 {
			t.Fatalf("silent source attempt bounds or status: %+v", status)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		reopened := f.open(t)
		if status := reopened.status(); status.Sweep != 1 || status.Spent != 16 || status.State != subtitlePassComplete {
			t.Fatalf("retry sweep or ledger lost after reopening: %+v", status)
		}
	})
}

func TestSubtitlePassRetryResumesReverseCursorAndCanRecoverPack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 0, 6)
		hash := f.items[0].key.hash
		for i := range f.items {
			f.items[i].key.hash = hash
			f.items[i].digest, _ = subtitlePlanKeyDigest(f.items[i].key)
		}
		var requested []int
		var block atomic.Bool
		block.Store(true)
		third := make(chan struct{})
		f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			if key.fileID == 3 && block.Load() {
				close(third)
				<-ctx.Done()
				return nil, subtitlePeerAttempt{}, ctx.Err()
			}
			if err := controls.reserve(4, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			requested = append(requested, key.fileID)
			if key.fileID <= 2 {
				return nil, subtitlePeerAttempt{Issued: true}, context.DeadlineExceeded
			}
			return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, nil
		}
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		awaitPass(t, p, subtitlePassComplete)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 50})
		select {
		case <-third:
		case <-time.After(3 * time.Second):
			t.Fatal("retry never reached the midpoint")
		}
		passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
		if status := awaitPass(t, p, subtitlePassPaused); status.Cursor != 3 || status.Sweep != 1 ||
			status.Spent != 20 || !slices.Equal(requested, []int{1, 2, 6, 5, 4}) {
			t.Fatalf("unexpected paused reverse traversal: requested=%v status=%+v", requested, status)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		block.Store(false)
		p = f.open(t)
		p.schedule = newSubtitlePassSchedule()
		if s := p.status(); s.Cursor != 3 || s.Sweep != 1 || s.State != subtitlePassPaused {
			t.Fatalf("reopened retry advanced without command: %+v", s)
		}
		passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id})
		status := awaitPass(t, p, subtitlePassComplete)
		if status.Cursor != 6 || status.Sweep != 1 || status.Spent != 32 || status.Tries != 8 ||
			!slices.Equal(requested, []int{1, 2, 6, 5, 4, 3, 2, 1}) || status.ByKind["tv"].Outcomes["peers"] != 4 {
			t.Fatalf("resumed reverse traversal skipped or repeated files: requested=%v status=%+v", requested, status)
		}
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassVerify, ID: id})
		if status := awaitPass(t, p, subtitlePassComplete); status.Checked != 6 || status.Ready != 4 {
			t.Fatalf("recovered pack plans not independently verified: %+v", status)
		}
	})
}

func TestSubtitlePassUsesObservedOverageBeforeNextGrant(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	f.deps.peers = func(_ context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		if err := controls.reserve(4, false, 0, false); err != nil {
			return nil, subtitlePeerAttempt{}, err
		}
		err := controls.reserve(4, false, 8, false)
		if !errors.Is(err, errSubtitlePassBudget) {
			t.Errorf("next grant ignored already observed bytes: %v", err)
		}
		return nil, subtitlePeerAttempt{Observed: 8, Issued: true}, err
	}
	p := f.open(t)
	p.schedule = newSubtitlePassSchedule()
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 11})
	s := awaitPass(t, p, subtitlePassComplete)
	if s.Charged != 4 || s.Observed != 8 || s.Spent != 8 || s.Sweep != 0 ||
		s.ByKind["movies"].Outcomes["budget_deferred"] != 1 {
		t.Fatalf("unexpected accounting after overage: %+v", s)
	}
}

func TestSubtitlePassOptInStorageGateStopsBeforePeerGrant(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	var space atomic.Bool
	space.Store(true)
	f.deps.storageReady = space.Load
	f.deps.peers = func(_ context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		space.Store(false)
		return nil, subtitlePeerAttempt{}, controls.reserve(4, false, 0, false)
	}
	p := f.open(t)
	p.schedule = newSubtitlePassSchedule()
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 11})
	s := awaitPass(t, p, subtitlePassPaused)
	if s.Reason != "storage_unavailable" || s.Cursor != 0 || s.Charged != 0 || s.Tries != 0 {
		t.Fatalf("storage pause took a grant: %+v", s)
	}
}

func TestSubtitlePassScheduledPausedWaitDoesNotStartItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := subtitlePassFixture(t, 1, 0)
		var busy atomic.Bool
		f.deps.busy = busy.Load
		p := f.open(t)
		p.schedule = newSubtitlePassSchedule()
		id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
		awaitPass(t, p, subtitlePassComplete)
		busy.Store(true)
		passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
		waitUntil(t, "playback wait", func() bool {
			return p.status().Scheduling.Waiting == "playback"
		})
		passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
		awaitPass(t, p, subtitlePassPaused)
		busy.Store(false)
		time.Sleep(3 * subtitlePassWaitPoll)
		if state := p.status().State; state != subtitlePassPaused {
			t.Fatalf("canceled wait resumed without command: %s", state)
		}
	})
}
