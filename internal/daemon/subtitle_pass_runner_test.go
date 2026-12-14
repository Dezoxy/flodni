package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

type subtitlePassTestFixture struct {
	mount *subtitleMount
	dir   string
	items []subtitlePassItem
	deps  subtitlePassDeps
	mu    sync.Mutex
	saved map[subtitleFileKey]bool
}

func subtitlePassFixture(t *testing.T, movies, tv int) *subtitlePassTestFixture {
	t.Helper()
	mount := newSubtitleMount(true, nil)
	t.Cleanup(func() { mount.cancel() })
	f := &subtitlePassTestFixture{mount: mount, dir: t.TempDir(), saved: make(map[subtitleFileKey]bool)}
	for i := 0; i < movies+tv; i++ {
		kind := "tv"
		if i < movies {
			kind = "movies"
		}
		key := subtitleFileKey{hash: fmt.Sprintf("%040x", i+1), fileID: i + 1, size: 1 << 20}
		digest, _ := subtitlePlanKeyDigest(key)
		f.items = append(f.items, subtitlePassItem{kind: kind, digest: digest, key: key, path: fmt.Sprintf("/source/%s/%d.mkv", kind, i)})
	}
	f.deps = subtitlePassDeps{
		inventory: func(context.Context, string, int, [][32]byte, func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
			return f.items, subtitlePassCensus{Movies: movies, TV: tv}, nil
		},
		matches: func(string, string, string, int, int64) bool { return true },
		lookup: func(_ context.Context, key subtitleFileKey) (*mkvfilter.Projection, bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return nil, f.saved[key], nil
		},
		local: func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
			return nil, torr.ErrStoredPieceUnavailable
		},
		peers: func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache, subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
			return nil, subtitlePeerAttempt{}, torr.ErrStoredPieceUnavailable
		},
		persist: func(ctx context.Context, key subtitleFileKey, _ *mkvfilter.Projection, check func(context.Context) error) error {
			if err := check(ctx); err != nil {
				return err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.saved[key] = true
			return nil
		},
		policy:  func(string) context.Context { return nil },
		current: func() bool { return true },
		busy:    func() bool { return false },
	}
	return f
}

func (f *subtitlePassTestFixture) open(t *testing.T) *subtitlePass {
	t.Helper()
	p, err := openSubtitlePass(f.mount, "/source", f.dir, f.deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("close maintenance pass: %v", err)
		}
	})
	return p
}

func passCommand(t *testing.T, p *subtitlePass, req subtitlePassRequest) subtitlePassStatus {
	t.Helper()
	status, err := p.command(req)
	if err != nil {
		t.Fatalf("%s: %v (status %+v)", req.Action, err, status)
	}
	return status
}

func awaitPass(t *testing.T, p *subtitlePass, state string) subtitlePassStatus {
	t.Helper()
	waitUntil(t, state+" subtitle maintenance phase", func() bool {
		got := p.status().State
		if got == subtitlePassFailed && state != subtitlePassFailed {
			t.Fatalf("subtitle maintenance failed: %+v", p.status())
		}
		return got == state
	})
	return passCommand(t, p, subtitlePassRequest{Action: "status"})
}

func TestSubtitlePassRunsDryLocalPeersAndAudit(t *testing.T) {
	f := subtitlePassFixture(t, 2, 3)
	f.saved[f.items[0].key] = true
	f.deps.local = func(_ context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		if key == f.items[1].key {
			return nil, nil
		}
		return nil, torr.ErrStoredPieceUnavailable
	}
	f.deps.peers = func(_ context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		switch key {
		case f.items[2].key:
			if err := controls.reserve(7, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			if err := controls.reserve(3, false, 0, false); err != nil {
				return nil, subtitlePeerAttempt{}, err
			}
			return nil, subtitlePeerAttempt{Observed: 13, Issued: true}, nil
		case f.items[3].key:
			return nil, subtitlePeerAttempt{}, nil // local metadata has since become available
		case f.items[4].key:
			return nil, subtitlePeerAttempt{}, controls.reserve(8, false, 0, false) // budget has 7 bytes left
		default:
			t.Error("peer phase reconsidered a verified disk hit")
			return nil, subtitlePeerAttempt{}, errors.New("unexpected peer request")
		}
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry, PerKind: 3}).ID
	dry := awaitPass(t, p, subtitlePassComplete)
	if id == "" || dry.ID != id || dry.Total != 5 || dry.Cursor != 5 || dry.Checked != 5 ||
		dry.Ready != 1 || dry.ByKind["movies"].Outcomes["locally_verifiable"] != 1 ||
		dry.ByKind["tv"].Outcomes["needs_data"] != 3 || len(f.saved) != 1 {
		t.Fatalf("dry run wrote or counted unverified plans: %+v", dry)
	}
	if _, err := p.command(subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 20}); !errors.Is(err, errSubtitlePassConflict) {
		t.Fatalf("peer phase before local completion: %v", err)
	}
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	local := awaitPass(t, p, subtitlePassComplete)
	if !local.LocalDone || local.Cursor != 5 || local.Ready != 2 || local.ByKind["movies"].Outcomes["local"] != 1 {
		t.Fatalf("local pass counters: %+v", local)
	}

	started := passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 20})
	if started.Phase != subtitlePassPeers || started.State != subtitlePassRunning || started.Cursor != 0 || started.Limit != 20 {
		t.Fatalf("new peer phase reported the previous phase: %+v", started)
	}
	peer := awaitPass(t, p, subtitlePassComplete)
	if peer.Cursor != 5 || peer.Ready != 4 || peer.Charged != 10 || peer.Observed != 13 || peer.Spent != 13 ||
		peer.Tries != 1 || peer.Unknown != 0 || peer.InFlight || peer.Reason != "budget_limit" ||
		peer.ByKind["tv"].Outcomes["peers"] != 1 || peer.ByKind["tv"].Outcomes["local"] != 1 ||
		peer.ByKind["tv"].Outcomes["budget_deferred"] != 1 {
		t.Fatalf("peer pass counters/provenance: %+v", peer)
	}

	delete(f.saved, f.items[1].key)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassVerify, ID: id})
	audit := awaitPass(t, p, subtitlePassComplete)
	if audit.Cursor != 5 || audit.Ready != 3 || audit.Checked != 5 || audit.Spent != 13 || audit.auditLosses != 1 ||
		audit.ByKind["movies"].Outcomes["local"] != 1 || audit.ByKind["tv"].Outcomes["peers"] != 1 {
		t.Fatalf("readiness audit altered preparation history or accounting: %+v", audit)
	}
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassVerify, ID: id})
	if next := awaitPass(t, p, subtitlePassComplete); next.auditLosses != 1 {
		t.Fatalf("repeated audit counted the same loss again: %+v", next)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := f.open(t)
	if got := reopened.status(); got.ID != "" || got.State != subtitlePassComplete || got.Ready != 0 || got.auditLosses != 0 ||
		got.Checked != 0 || got.Tries != 1 || got.Spent != 13 || got.ByKind["tv"].Outcomes["peers"] != 1 {
		t.Fatalf("reopened status reported stale readiness or lost durable history: %+v", got)
	}
	if _, err := reopened.command(subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 100}); !errors.Is(err, errSubtitlePassConflict) {
		t.Fatalf("completed peer pass admitted a second budget: %v", err)
	}
}

func TestSubtitlePassRecoversInterruptedGrantWithoutRefund(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	store, err := openSubtitlePassStore(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	digest := f.items[0].digest
	id := "228b5a8bfedc406392dfdb9146a0ad73"
	if err := store.replace(t.Context(), subtitlePassHead{
		ID: id, Phase: subtitlePassPeers, State: subtitlePassRunning, Census: subtitlePassCensus{Movies: 1},
		Limit: 50, Charged: 10, Spent: 10, LocalDone: true, InFlight: true,
	}, []subtitlePassRow{{Digest: digest, Kind: "movies", Outcome: "needs_data", Tries: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f.deps.peers = func(_ context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		if err := controls.reserve(5, false, 0, false); err != nil {
			return nil, subtitlePeerAttempt{}, err
		}
		return nil, subtitlePeerAttempt{Observed: 8, Issued: true}, torr.ErrStoredPieceUnavailable
	}
	p := f.open(t)
	s := awaitPass(t, p, subtitlePassPaused)
	if s.ID != id || s.Reason != "metering_unknown" || s.InFlight || s.Unknown != 1 ||
		s.Cursor != 0 || s.Checked != 0 || s.Spent != 10 || s.Tries != 1 {
		t.Fatalf("crash recovery changed the debit or resumed automatically: %+v", s)
	}
	if _, err := p.command(subtitlePassRequest{Action: "resume", ID: id, Budget: 500}); !errors.Is(err, errSubtitlePassInvalid) {
		t.Fatalf("resume changed the approved budget: %v", err)
	}
	passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id})
	s = awaitPass(t, p, subtitlePassComplete)
	if s.Unknown != 1 || s.Cursor != 1 || s.Spent != 18 || s.Charged != 15 || s.Observed != 8 || s.Tries != 2 {
		t.Fatalf("resume reused an old grant or lost usage: %+v", s)
	}
}

func TestSubtitlePassPauseAndStopKeepsPeerDebits(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	granted := make(chan struct{})
	f.deps.peers = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		if err := controls.reserve(10, false, 0, false); err != nil {
			return nil, subtitlePeerAttempt{}, err
		}
		close(granted)
		<-ctx.Done()
		return nil, subtitlePeerAttempt{Observed: 3, Unknown: true, Issued: true}, ctx.Err()
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 40})
	select {
	case <-granted:
	case <-time.After(time.Second):
		t.Fatal("peer worker never requested a grant")
	}
	passCommand(t, p, subtitlePassRequest{Action: "pause", ID: id})
	s := awaitPass(t, p, subtitlePassPaused)
	if s.Reason != "metering_unknown" || s.Cursor != 0 || s.Spent != 10 || s.Charged != 10 ||
		s.Observed != 3 || s.Unknown != 1 || s.InFlight || s.Tries != 1 {
		t.Fatalf("pause refunded a grant or advanced an unfinished item: %+v", s)
	}
	passCommand(t, p, subtitlePassRequest{Action: "stop", ID: id})
	s = awaitPass(t, p, subtitlePassStopped)
	if s.Spent != 10 || s.Unknown != 1 || s.Cursor != 0 {
		t.Fatalf("stop cleared usage: %+v", s)
	}
}

func TestSubtitlePassPausesOnLifecycleContentionAndResumesSameItem(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	attempts := 0
	f.deps.peers = func(_ context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		if key != f.items[0].key {
			t.Error("attempt skipped the blocked item")
		}
		if err := controls.reserve(4, false, 0, false); err != nil {
			return nil, subtitlePeerAttempt{}, err
		}
		attempts++
		if attempts == 1 {
			return nil, subtitlePeerAttempt{}, fmt.Errorf("wake: %w", torr.ErrTorrentLifecycleBusy)
		}
		return nil, subtitlePeerAttempt{Observed: 4, Issued: true}, nil
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	awaitPass(t, p, subtitlePassComplete)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 12})
	s := awaitPass(t, p, subtitlePassPaused)
	if s.Reason != "engine_busy" || s.Cursor != 0 || s.Limit != 12 || s.Spent != 4 ||
		s.Charged != 4 || s.Tries != 1 || s.Observed != 0 || s.Unknown != 0 || s.InFlight ||
		s.ByKind["movies"].Outcomes["needs_data"] != 1 {
		t.Fatalf("lifecycle contention advanced the pass, lost the charge, or changed the row: %+v", s)
	}
	passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id})
	s = awaitPass(t, p, subtitlePassComplete)
	if s.Cursor != 1 || s.Ready != 1 || s.Spent != 8 || s.Charged != 8 || s.Tries != 2 || s.Observed != 4 {
		t.Fatalf("resumed without retrying the same item or preserving its original debit: %+v", s)
	}
}

func TestSubtitlePassCanceledInventoryKeepsPreviousSnapshot(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	original := f.deps.inventory
	var block bool
	scanning := make(chan struct{})
	f.deps.inventory = func(ctx context.Context, source string, limit int, prio [][32]byte, progress func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
		if !block {
			return original(ctx, source, limit, prio, progress)
		}
		close(scanning)
		<-ctx.Done()
		return nil, subtitlePassCensus{}, ctx.Err()
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	block = true
	fresh := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry, ID: id})
	<-scanning
	if fresh.ID == id {
		t.Fatal("replacing snapshot did not get a new ID")
	}
	if _, err := p.command(subtitlePassRequest{Action: "pause", ID: id}); !errors.Is(err, errSubtitlePassConflict) {
		t.Fatalf("stale ID paused pending inventory: %v", err)
	}
	if s, err := p.command(subtitlePassRequest{Action: "pause", ID: fresh.ID}); !errors.Is(err, errSubtitlePassConflict) ||
		s.State != subtitlePassRunning || s.Reason != "" {
		t.Fatalf("pause accepted before there was a resumable snapshot: %v (%+v)", err, s)
	}
	passCommand(t, p, subtitlePassRequest{Action: "stop", ID: fresh.ID})
	if s := awaitPass(t, p, subtitlePassComplete); s.ID != id || s.Total != 1 || s.Cursor != 1 {
		t.Fatalf("canceling an uncommitted fresh inventory changed the durable snapshot: %+v", s)
	}
	head, _, err := p.store.load(t.Context())
	if err != nil || head.ID != id {
		t.Fatalf("old persisted manifest not preserved: id=%q err=%v", head.ID, err)
	}
}

func TestSubtitlePassRejectsHaltDuringFinalCheckpoint(t *testing.T) {
	f := subtitlePassFixture(t, 0, 0)
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	// Hold Bolt's writer slot so the terminal save cannot finish until the
	// operator has made both requests. Status still needs to be responsive.
	tx, err := p.store.db.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	ctx, cancel := context.WithCancel(f.mount.ctx)
	defer cancel()
	p.mu.Lock()
	head := p.head
	head.Phase, head.State = subtitlePassVerify, subtitlePassRunning
	job := &subtitlePassJob{request: subtitlePassRequest{Action: subtitlePassVerify, ID: id},
		head: head, started: true, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	p.head, p.active = head, job
	p.mu.Unlock()
	go func() {
		p.finish(job, head, nil)
		p.mu.Lock()
		p.active = nil
		close(job.done)
		p.mu.Unlock()
	}()
	waitUntil(t, "terminal checkpoint", func() bool {
		if !p.mu.TryLock() {
			return false
		}
		defer p.mu.Unlock()
		return job.finalizing
	})
	replies := make(chan error, 2)
	go func() {
		for _, action := range []string{"pause", "stop"} {
			s, err := p.command(subtitlePassRequest{Action: action, ID: id})
			if !errors.Is(err, errSubtitlePassConflict) || s.State != subtitlePassRunning || s.Reason != "" {
				replies <- fmt.Errorf("%s reported acceptance after terminal checkpoint began: %v (%+v)", action, err, s)
			} else {
				replies <- nil
			}
		}
	}()
	for range 2 {
		select {
		case err := <-replies:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("terminal checkpoint blocked command handling")
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx = nil
	if s := awaitPass(t, p, subtitlePassComplete); s.ID != id || s.Phase != subtitlePassVerify || s.Reason != "" {
		t.Fatalf("unexpected terminal status: %+v", s)
	}
}

func TestSubtitlePassResumesVerifyFromFreshEvidence(t *testing.T) {
	f := subtitlePassFixture(t, 1, 1)
	f.saved[f.items[1].key] = true // the first plan disappeared since the interrupted audit
	id := "228b5a8bfedc406392dfdb9146a0ad73"
	store, err := openSubtitlePassStore(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.replace(t.Context(), subtitlePassHead{
		ID: id, Phase: subtitlePassVerify, State: subtitlePassPaused, Reason: "operator_pause", Cursor: 1,
		Census: subtitlePassCensus{Movies: 1, TV: 1}, Limit: 30, Spent: 10, Charged: 10, LocalDone: true,
	}, []subtitlePassRow{
		{Digest: f.items[0].digest, Kind: "movies", Outcome: "peers", Tries: 1, Ready: true},
		{Digest: f.items[1].digest, Kind: "tv", Outcome: "local", Ready: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f.deps.local = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		t.Error("verify tried preparing a plan")
		return nil, torr.ErrStoredPieceUnavailable
	}
	p := f.open(t)
	if s := awaitPass(t, p, subtitlePassPaused); s.Cursor != 1 || s.Checked != 0 {
		t.Fatalf("reopened verify ran before explicit resume or reported stale evidence: %+v", s)
	}
	if s := passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id}); s.Cursor != 0 || s.Phase != subtitlePassVerify {
		t.Fatalf("resumed without the prefix: %+v", s)
	}
	if s := awaitPass(t, p, subtitlePassComplete); s.Cursor != 2 || s.Checked != 2 || s.Ready != 1 ||
		s.Spent != 10 || s.Limit != 30 || s.ByKind["movies"].Outcomes["peers"] != 1 {
		t.Fatalf("resumed verify missed the prefix or changed historical accounting: %+v", s)
	}
}

func TestSubtitlePassRechecksStubAfterDiskHit(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	var present atomic.Bool
	present.Store(true)
	f.deps.matches = func(string, string, string, int, int64) bool { return present.Load() }
	lookup, release := make(chan struct{}), make(chan struct{})
	f.deps.lookup = func(ctx context.Context, _ subtitleFileKey) (*mkvfilter.Projection, bool, error) {
		close(lookup)
		select {
		case <-release:
			return nil, true, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	p := f.open(t)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry})
	select {
	case <-lookup:
	case <-time.After(time.Second):
		t.Fatal("disk lookup did not start")
	}
	present.Store(false)
	close(release)
	if s := awaitPass(t, p, subtitlePassComplete); s.Checked != 1 || s.Ready != 0 ||
		s.ByKind["movies"].Outcomes["replaced"] != 1 {
		t.Fatalf("disk hit for an obsolete stub counted as ready: %+v", s)
	}
}

func TestSubtitlePassPeerPolicyStopsPreparation(t *testing.T) {
	for _, policyErr := range []error{subtitlePassPolicyBlocked, subtitleWarmPolicy} {
		t.Run(policyErr.Error(), func(t *testing.T) {
			f := subtitlePassFixture(t, 1, 0)
			f.deps.peers = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache, subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
				return nil, subtitlePeerAttempt{}, policyErr
			}
			p := f.open(t)
			id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
			awaitPass(t, p, subtitlePassComplete)
			passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
			awaitPass(t, p, subtitlePassComplete)
			passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 1})
			if s := awaitPass(t, p, subtitlePassComplete); s.Spent != 0 || s.Ready != 0 ||
				s.ByKind["movies"].Outcomes["policy"] != 1 {
				t.Fatalf("blocked peer read was misclassified: %+v", s)
			}
		})
	}
}

func TestSubtitlePassStopFromStoragePause(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	f.deps.lookup = func(context.Context, subtitleFileKey) (*mkvfilter.Projection, bool, error) {
		return nil, false, errSubtitlePlanDiskUnavailable
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	if s := awaitPass(t, p, subtitlePassPaused); s.Reason != "storage_unavailable" || s.Cursor != 0 || s.Checked != 0 {
		t.Fatalf("failed lookup did not pause awaiting explicit action: %+v", s)
	}
	passCommand(t, p, subtitlePassRequest{Action: "stop", ID: id})
	if s := awaitPass(t, p, subtitlePassStopped); s.Reason != "operator_stop" || s.Cursor != 0 {
		t.Fatalf("stop unexpectedly required working plan storage: %+v", s)
	}
}

func TestSubtitlePassYieldsInFlightPreparationToPlayback(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	var busy, block atomic.Bool
	f.deps.busy = busy.Load
	entered := make(chan struct{})
	f.deps.local = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		if !block.Load() {
			return nil, nil
		}
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	block.Store(true)
	passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("local parser did not start")
	}
	busy.Store(true)
	if s := awaitPass(t, p, subtitlePassPaused); s.Reason != "playback" || s.Cursor != 0 || s.Ready != 0 {
		t.Fatalf("local preparation did not yield to playback: %+v", s)
	}
	busy.Store(false)
	block.Store(false)
	passCommand(t, p, subtitlePassRequest{Action: "resume", ID: id})
	if s := awaitPass(t, p, subtitlePassComplete); !s.LocalDone || s.Ready != 1 || s.Cursor != 1 {
		t.Fatalf("resumed local preparation did not persist its plan: %+v", s)
	}
}
