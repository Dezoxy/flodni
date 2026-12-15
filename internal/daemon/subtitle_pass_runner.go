package daemon

import (
	"context"
	"errors"
	"math"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

var errSubtitlePassSourceInUse = errors.New("subtitle maintenance source is in foreground use")

type subtitlePassPause string

func (r subtitlePassPause) Error() string { return string(r) }

const (
	subtitlePassBusy               subtitlePassPause = "playback"
	subtitlePassEngineBusy         subtitlePassPause = "engine_busy"
	subtitlePassImportBusy         subtitlePassPause = "import"
	subtitlePassWarmerBusy         subtitlePassPause = "warmer"
	subtitlePassMountChanged       subtitlePassPause = "mount_changed"
	subtitlePassStorageUnavailable subtitlePassPause = "storage_unavailable"
	subtitlePassStorageFull        subtitlePassPause = "storage_full"
	subtitlePassMeterUnknown       subtitlePassPause = "metering_unknown"
	subtitlePassPolicyBlocked      subtitlePassPause = "policy"
	subtitlePassStubChanged        subtitlePassPause = "replaced"
)

var (
	errSubtitlePassCheckpoint = errors.New("subtitle maintenance checkpoint failed")
	errSubtitlePassBudget     = errors.New("subtitle maintenance peer budget exhausted")
)

func (p *subtitlePass) run(job *subtitlePassJob) {
	defer func() {
		job.cancel()
		p.mu.Lock()
		p.active = nil
		close(job.done)
		p.mu.Unlock()
	}()
	head := job.head
	if s := p.schedule; s != nil && head.Phase == subtitlePassPeers && job.request.Action != "stop" {
		s.peerPhase.Store(true)
		defer s.peerPhase.Store(false)
		defer s.steady.Store(false)
	}
	if job.request.Action == "stop" {
		p.finish(job, head, nil)
		return
	}
	if job.request.Action == subtitlePassDry {
		if err := p.startSnapshot(job, &head); err != nil {
			if job.ctx.Err() == nil {
				p.mu.Lock()
				p.failure = "inventory_error"
				p.mu.Unlock()
			}
			return
		}
	} else if err := p.checkpoint(head, -1, subtitlePassRow{}, false); err != nil {
		return
	}
	if p.items == nil {
		if err := p.restoreItems(job.ctx); err != nil {
			if job.ctx.Err() == nil {
				p.finish(job, head, subtitlePassPause("inventory_error"))
			} else {
				p.finish(job, head, job.ctx.Err())
			}
			return
		}
	}
	err := p.runItems(job, &head)
	p.finish(job, head, err)
}

func (p *subtitlePass) startSnapshot(job *subtitlePassJob, head *subtitlePassHead) error {
	gate := newSubtitlePassCensusGate(p, job.ctx)
	if err := gate.check(true); err != nil {
		return err
	}
	items, census, err := p.deps.inventory(job.ctx, p.source, job.request.PerKind, job.request.Priority, gate.progress)
	if err != nil {
		return err
	}
	rows := make([]subtitlePassRow, 0, len(items))
	index := make(map[[32]byte]subtitlePassItem, len(items))
	for _, item := range items {
		if err := gate.progress(); err != nil {
			return err
		}
		rows = append(rows, subtitlePassRow{Digest: item.digest, Kind: item.kind, Outcome: "pending"})
		index[item.digest] = item
	}
	head.Census = census
	if err := gate.check(true); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(job.ctx, gate.remaining)
	defer cancel()
	if err := p.store.replace(ctx, *head, rows); err != nil {
		return err
	}
	p.mu.Lock()
	p.head, p.rows, p.items = *head, rows, index
	p.resetCounts()
	job.started = true
	p.mu.Unlock()
	return nil
}

func (p *subtitlePass) restoreItems(ctx context.Context) error {
	gate := newSubtitlePassCensusGate(p, ctx)
	if err := gate.check(true); err != nil {
		return err
	}
	items, _, err := p.deps.inventory(ctx, p.source, 0, nil, gate.progress)
	if err != nil {
		return err
	}
	index := make(map[[32]byte]subtitlePassItem, len(items))
	for _, item := range items {
		if err := gate.progress(); err != nil {
			return err
		}
		index[item.digest] = item
	}
	if err := gate.check(true); err != nil {
		return err
	}
	p.items = index
	return nil
}

func (p *subtitlePass) viewingSourceInUse(hash string) bool {
	return p.schedule != nil && p.schedule.steady.Load() &&
		p.deps.sourceInUse != nil && p.deps.sourceInUse(hash)
}

func (p *subtitlePass) runItems(job *subtitlePassJob, head *subtitlePassHead) error {
	if p.schedule != nil && head.Phase == subtitlePassPeers &&
		(head.Limit >= subtitlePassWorkerLimit*subtitlePassLaneRoom || head.Ahead != 0) {
		return p.runParallelItems(job, head)
	}
	misses := make(map[string]int)
	if p.schedule != nil && head.Phase == subtitlePassPeers {
		for cursor := range head.Cursor {
			index := subtitlePassVisitIndex(len(p.rows), cursor, head.Sweep)
			p.recordPeerMiss(misses, head.Sweep, p.rows[index])
		}
	}
	forceWake := false
	engineBackoffs := 0
	for {
		if err := job.ctx.Err(); err != nil {
			return err
		}
		if head.Cursor == len(p.rows) {
			if p.schedule == nil || !p.beginPeerRetry(head) {
				return nil
			}
			clear(misses)
			if err := p.checkpoint(*head, -1, subtitlePassRow{}, false); err != nil {
				return err
			}
			if err := p.schedule.wait(job.ctx, 0, false, subtitlePassWaitRetry, p.admit); err != nil {
				return err
			}
		}
		if p.schedule != nil {
			if err := p.schedule.wait(job.ctx, 0, false, subtitlePassWaitNone, p.admit); err != nil {
				return err
			}
		} else if err := p.admit(); err != nil {
			return err
		}
		index := subtitlePassVisitIndex(len(p.rows), head.Cursor, head.Sweep)
		row := p.rows[index]
		if head.Sweep == 1 && !subtitlePassRetryRow(row) {
			head.advanceParallelCursor()
			continue
		}
		item := p.items[row.Digest]
		checked, err := p.runItem(job.ctx, head, index, &row, forceWake, misses[library.CanonicalHash(item.key.hash)] >= 2, engineBackoffs >= 2)
		if errors.Is(err, errSubtitlePassCheckpoint) {
			return err
		}
		if err == nil {
			forceWake = false
			engineBackoffs = 0
			head.advanceParallelCursor()
			if p.schedule != nil && head.Phase == subtitlePassPeers {
				p.recordPeerMiss(misses, head.Sweep, row)
			}
		}
		if err == nil || checked || head.Phase == subtitlePassPeers {
			if saveErr := p.checkpoint(*head, index, row, checked); saveErr != nil {
				return saveErr
			}
		}
		if err == nil {
			continue
		}
		if p.schedule == nil {
			return err
		}
		switch {
		case errors.Is(err, errSubtitlePassWaitWake):
			forceWake = true // the live hint changed before any wake reservation
		case errors.Is(err, errSubtitlePassWaitRate):
		case errors.Is(err, subtitlePassEngineBusy):
			engineBackoffs++
			if err := p.schedule.wait(job.ctx, 0, false, subtitlePassWaitEngine, p.admit); err != nil {
				return err
			}
		case subtitlePassWaitFor(err) != subtitlePassWaitNone:
		default:
			return err
		}
	}
}

// Retry from the opposite end so a source-wide timeout at one offset does not
// make the second sweep repeat the same sample.
func subtitlePassVisitIndex(rows, cursor, sweep int) int {
	if sweep == 1 {
		return rows - 1 - cursor
	}
	return cursor
}

func subtitlePassRetryRow(row subtitlePassRow) bool {
	if row.Ready || row.Tries >= 2 {
		return false
	}
	switch row.Outcome {
	case "peer_zero", "peer_retry", "source_deferred", "engine_deferred":
		return true
	}
	return false
}

func (p *subtitlePass) beginPeerRetry(head *subtitlePassHead) bool {
	if head.Phase != subtitlePassPeers || head.Sweep != 0 || head.BudgetClosed || head.Spent >= head.Limit {
		return false
	}
	for _, row := range p.rows {
		if subtitlePassRetryRow(row) {
			head.Sweep, head.Cursor = 1, 0
			return true
		}
	}
	return false
}

func (p *subtitlePass) recordPeerMiss(misses map[string]int, sweep int, row subtitlePassRow) {
	if item, ok := p.items[row.Digest]; ok {
		if row.Outcome == "peers" || row.Outcome == "peer_retry" || row.Outcome == "peer_partial" {
			delete(misses, library.CanonicalHash(item.key.hash))
		} else if sweep == 0 && row.Outcome == "peer_zero" || sweep == 1 && row.Outcome == "peer_unavailable" && row.Tries > 0 {
			hash := library.CanonicalHash(item.key.hash)
			misses[hash] = min(2, misses[hash]+1)
		}
	}
}

func (p *subtitlePass) finish(job *subtitlePassJob, head subtitlePassHead, err error) {
	if errors.Is(err, errSubtitlePassCheckpoint) {
		return
	}
	// Once the terminal transition is chosen, later commands conflict until
	// the checkpoint finishes. Keep the command lock out of disk I/O.
	p.mu.Lock()
	job.finalizing = true
	halt, canceled := job.halt, job.ctx.Err() != nil
	p.mu.Unlock()

	head.State, head.Reason = subtitlePassComplete, ""
	var pause subtitlePassPause
	switch {
	case job.request.Action == "stop" || halt == subtitlePassStopRequested:
		head.State, head.Reason = subtitlePassStopped, "operator_stop"
	case errors.As(err, &pause):
		head.State, head.Reason = subtitlePassPaused, string(pause)
	case halt == subtitlePassPauseRequested:
		head.State, head.Reason = subtitlePassPaused, "operator_pause"
	case canceled:
		head.State, head.Reason = subtitlePassPaused, "shutdown"
	case err != nil:
		head.State, head.Reason = subtitlePassFailed, "checkpoint_error"
	case head.Phase == subtitlePassLocal:
		head.LocalDone = true
	case head.Phase == subtitlePassPeers && head.BudgetClosed:
		head.Reason = "budget_limit"
	}
	// A stopped pass can also follow a failed peer checkpoint. Its last
	// durable reservation remains spent and the unobserved attempt is counted.
	head.settleInterrupted()
	if head.State == subtitlePassStopped {
		head.Ahead = 0
	}
	_ = p.checkpoint(head, -1, subtitlePassRow{}, false)
}

func (p *subtitlePass) admit() error {
	if p.mount.ctx.Err() != nil || !p.deps.current() {
		return subtitlePassMountChanged
	}
	if s := p.schedule; s != nil {
		now := time.Now()
		peerPhase := s.peerPhase.Load()
		if peerPhase && s.urgent.busy(now) || !peerPhase && s.foreground.busy(now) {
			return subtitlePassBusy
		}
		if s.importing.busy(now) {
			return subtitlePassImportBusy
		}
		steady := peerPhase && p.deps.steady != nil && p.deps.steady()
		s.steady.Store(steady)
		if steady {
			if s.urgent.busy(now) || p.deps.steadyBusy != nil && p.deps.steadyBusy() {
				return subtitlePassBusy
			}
			if p.deps.steadyWarmBusy != nil && p.deps.steadyWarmBusy() {
				return subtitlePassWarmerBusy
			}
			return nil
		}
		if s.foreground.busy(now) {
			return subtitlePassBusy
		}
	}
	if p.deps.busy() {
		return subtitlePassBusy
	}
	if p.deps.warmBusy != nil && p.deps.warmBusy() {
		return subtitlePassWarmerBusy
	}
	return nil
}

func (p *subtitlePass) runItem(parent context.Context, head *subtitlePassHead, index int, row *subtitlePassRow, forceWake, sourceDeferred, deferEngineBusy bool) (bool, error) {
	item, ok := p.items[row.Digest]
	if !ok || !p.matches(item) {
		p.itemOutcome(head, row, false, "replaced")
		return true, nil
	}
	lookup, finishLookup := context.WithTimeout(parent, 4*time.Second)
	_, hit, err := p.deps.lookup(lookup, item.key)
	lookupErr := lookup.Err()
	finishLookup()
	if err := parent.Err(); err != nil {
		return false, err
	}
	if !p.deps.current() {
		return false, subtitlePassMountChanged
	}
	if err != nil || lookupErr != nil {
		return false, subtitlePassStorageUnavailable
	}
	if hit {
		if !p.matches(item) {
			p.itemOutcome(head, row, false, "replaced")
			return true, nil
		}
		p.itemOutcome(head, row, true, "cached")
		if head.Phase == subtitlePassLocal || head.Phase == subtitlePassPeers {
			p.mount.noteStoredPlan(item.key)
		}
		return true, nil
	}
	row.Ready = false
	if head.Phase == subtitlePassVerify {
		return true, nil
	}

	policy := p.deps.policy(item.key.hash)
	if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
		p.itemOutcome(head, row, false, "policy")
		return true, nil
	}
	if head.Phase == subtitlePassPeers {
		if row.Outcome == "error" {
			return true, nil // a format error from local preparation cannot be fixed by more pieces
		}
		if row.Tries >= 2 {
			p.itemOutcome(head, row, false, "attempts_exhausted")
			return true, nil
		}
		if head.BudgetClosed || head.Spent >= head.Limit {
			head.BudgetClosed = true
			p.itemOutcome(head, row, false, "budget_deferred")
			return true, nil
		}
	}
	if err := p.admit(); err != nil {
		return true, err
	}
	if head.Phase != subtitlePassDry && p.deps.storageReady != nil && !p.deps.storageReady() {
		return true, subtitlePassStorageUnavailable
	}

	viewingSourceInUse := head.Phase == subtitlePassPeers && p.viewingSourceInUse(item.key.hash)
	peer := head.Phase == subtitlePassPeers && !sourceDeferred && !viewingSourceInUse
	admit := p.admit
	peerAdmit := func() error {
		if err := p.admit(); err != nil {
			return err
		}
		if lane, ok := parent.Value(subtitlePassLaneKey{}).(*subtitlePassLane); ok &&
			!lane.steady && p.schedule.steady.Load() {
			return errSubtitlePassViewing
		}
		if p.viewingSourceInUse(item.key.hash) {
			return errSubtitlePassSourceInUse
		}
		return nil
	}
	limit := 4 * time.Second
	if peer {
		if s := p.schedule; s != nil {
			bytes := int(min(head.Limit-head.Spent, subtitleLocalPieceBytes))
			lane, _ := parent.Value(subtitlePassLaneKey{}).(*subtitlePassLane)
			if lane != nil && !lane.steady {
				bytes = min(bytes, subtitlePassParallelFirstPiece)
			}
			wake := forceWake || p.deps.live != nil && !p.deps.live(item.key.hash)
			var err error
			if lane != nil && wake {
				// Wake contention belongs to preflight. This parent context
				// ends promptly on pressure and has no item read deadline.
				err = lane.waitForRate(parent, bytes, true, peerAdmit)
			} else {
				err = s.wait(parent, bytes, wake, subtitlePassWaitNone, peerAdmit)
			}
			if errors.Is(err, errSubtitlePassSourceInUse) {
				peer, viewingSourceInUse = false, true
			} else if err != nil {
				return true, err
			}
			if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
				p.itemOutcome(head, row, false, "policy")
				return true, nil
			}
			if !p.matches(item) {
				p.itemOutcome(head, row, false, "replaced")
				return true, nil
			}
		}
		if peer {
			limit = 20 * time.Second
			admit = peerAdmit
		}
	}
	ctx, finish := context.WithTimeout(parent, limit)
	defer finish()
	ctx, stop := p.watchItem(ctx, policy, admit)
	defer stop()
	var projection *mkvfilter.Projection
	var attempt subtitlePeerAttempt
	priorGrants := head.Charged
	if peer {
		projection, attempt, err = p.preparePeer(ctx, head, index, row, item, policy, admit)
	} else {
		projection, err = p.deps.local(ctx, item.key, warmup.DiskWarmup)
	}
	if errors.Is(err, errSubtitlePassCheckpoint) {
		return false, err
	}
	if errors.Is(err, subtitlePassMeterUnknown) {
		return true, err
	}
	if errors.Is(err, torr.ErrTorrentLifecycleBusy) {
		if deferEngineBusy || row.Tries >= 2 {
			p.itemOutcome(head, row, false, "engine_deferred")
			return true, nil
		}
		return true, subtitlePassEngineBusy
	}
	if errors.Is(err, errSubtitlePassWaitWake) || errors.Is(err, errSubtitlePassWaitRate) ||
		errors.Is(err, errSubtitlePassWaitPeers) || errors.Is(err, errSubtitlePassViewing) {
		return true, err
	}
	if cause := context.Cause(ctx); cause != nil {
		var pause subtitlePassPause
		if errors.Is(cause, errSubtitlePassViewing) {
			return true, cause
		}
		if errors.As(cause, &pause) {
			if pause == subtitlePassPolicyBlocked {
				p.itemOutcome(head, row, false, "policy")
				return true, nil
			}
			return true, pause
		}
		if parent.Err() != nil {
			return true, parent.Err()
		}
		err = cause
	}
	if err != nil {
		switch {
		case errors.Is(err, errSubtitlePassBudget):
			p.itemOutcome(head, row, false, "budget_deferred")
		case errors.Is(err, subtitlePassPolicyBlocked), errors.Is(err, subtitleWarmPolicy):
			p.itemOutcome(head, row, false, "policy")
		case errors.Is(err, subtitlePassStubChanged):
			p.itemOutcome(head, row, false, "replaced")
		case subtitlePassWaitFor(err) != subtitlePassWaitNone,
			errors.Is(err, subtitlePassMountChanged), errors.Is(err, subtitlePassStorageUnavailable):
			return true, err
		case errors.Is(err, errSubtitlePassSourceInUse),
			viewingSourceInUse && (errors.Is(err, torr.ErrStoredPieceUnavailable) ||
				errors.Is(err, errSubtitleLocalBudget) || errors.Is(err, context.DeadlineExceeded)):
			p.schedule.deferred.Add(1)
			p.itemOutcome(head, row, false, "source_deferred")
		case errors.Is(err, torr.ErrStoredPieceUnavailable), errors.Is(err, errSubtitleLocalBudget),
			errors.Is(err, context.DeadlineExceeded):
			p.recordNeedsData(head, row, attempt, sourceDeferred, err)
		default:
			p.itemOutcome(head, row, false, "error")
		}
		return true, nil
	}

	if head.Phase == subtitlePassDry {
		p.itemOutcome(head, row, false, "locally_verifiable")
		return true, nil
	}
	if err := p.admit(); err != nil {
		return true, err
	}
	if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
		p.itemOutcome(head, row, false, "policy")
		return true, nil
	}
	if !p.matches(item) {
		p.itemOutcome(head, row, false, "replaced")
		return true, nil
	}

	err = p.deps.persist(ctx, item.key, projection, func(ctx context.Context) error {
		// Admission runs on the disk worker. Keep engine, playback and
		// bookkeeping locks out of it.
		if !p.deps.current() {
			return subtitlePassMountChanged
		}
		if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
			return subtitlePassPolicyBlocked
		}
		if !p.matches(item) {
			return subtitlePassStubChanged
		}
		return ctx.Err()
	})
	if err != nil {
		if parent.Err() != nil {
			return true, parent.Err()
		}
		switch {
		case errors.Is(err, subtitlePassPolicyBlocked), errors.Is(context.Cause(ctx), subtitlePassPolicyBlocked):
			p.itemOutcome(head, row, false, "policy")
		case errors.Is(err, subtitlePassStubChanged):
			p.itemOutcome(head, row, false, "replaced")
		case errors.Is(err, errSubtitlePassSourceInUse), errors.Is(context.Cause(ctx), errSubtitlePassSourceInUse):
			p.schedule.deferred.Add(1)
			p.itemOutcome(head, row, false, "source_deferred")
		case errors.Is(err, errSubtitlePlanDiskFull):
			return true, subtitlePassStorageFull
		case errors.Is(err, errSubtitlePlanDiskUnsupported):
			p.itemOutcome(head, row, false, "error")
		case errors.Is(err, subtitlePassMountChanged), errors.Is(context.Cause(ctx), subtitlePassMountChanged):
			return true, subtitlePassMountChanged
		case subtitlePassWaitFor(context.Cause(ctx)) != subtitlePassWaitNone,
			errors.Is(context.Cause(ctx), errSubtitlePassViewing):
			return true, context.Cause(ctx)
		default:
			return true, subtitlePassStorageUnavailable
		}
		return true, nil
	}
	if !p.matches(item) {
		p.itemOutcome(head, row, false, "replaced")
		return true, nil
	}
	if head.Charged > priorGrants {
		p.itemOutcome(head, row, true, "peers")
	} else {
		p.itemOutcome(head, row, true, "local")
	}
	p.mount.noteStoredPlan(item.key)
	return true, nil
}

func (p *subtitlePass) recordNeedsData(head *subtitlePassHead, row *subtitlePassRow, attempt subtitlePeerAttempt, sourceDeferred bool, err error) {
	outcome := "needs_data"
	if s := p.schedule; s != nil && head.Phase == subtitlePassPeers {
		if sourceDeferred {
			s.deferred.Add(1)
			outcome = "source_deferred"
			if head.Sweep == 1 && row.Tries > 0 && row.Outcome == "peer_zero" {
				outcome = "peer_unavailable"
			}
		} else if attempt.Issued && !errors.Is(err, errSubtitleLocalBudget) {
			if errors.Is(err, context.DeadlineExceeded) {
				s.timeouts.Add(1)
			}
			if attempt.Observed == 0 && !attempt.Unknown {
				outcome = "peer_zero"
				if head.Sweep == 1 {
					outcome = "peer_unavailable"
				}
			} else {
				outcome = "peer_retry"
				if head.Sweep == 1 {
					outcome = "peer_partial"
				}
			}
		}
	}
	p.itemOutcome(head, row, false, outcome)
}

func (p *subtitlePass) itemOutcome(head *subtitlePassHead, row *subtitlePassRow, ready bool, outcome string) {
	row.Ready = ready
	if head.Phase == subtitlePassVerify {
		return // final audit evidence is independent from preparation history
	}
	if outcome == "cached" && (row.Outcome == "local" || row.Outcome == "peers") {
		return
	}
	row.Outcome = outcome
}

func (p *subtitlePass) matches(item subtitlePassItem) bool {
	return p.deps.matches(p.source, item.path, item.key.hash, item.key.fileID, item.key.size)
}

func (p *subtitlePass) watchItem(parent context.Context, policy context.Context, admit func() error) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	var policyDone <-chan struct{}
	if policy != nil {
		policyDone = policy.Done()
	}
	var foreground <-chan struct{}
	if p.schedule != nil {
		foreground = p.schedule.changed
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(subtitleWarmPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-policyDone:
				cancel(subtitlePassPolicyBlocked)
				return
			case <-foreground:
				if err := admit(); err != nil {
					cancel(err)
					return
				}
			case <-ticker.C:
				if warmPolicyUnavailable.Load() {
					cancel(subtitlePassPolicyBlocked)
					return
				}
				if err := admit(); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
	}
}

func (p *subtitlePass) preparePeer(ctx context.Context, head *subtitlePassHead, index int, row *subtitlePassRow, item subtitlePassItem, policy context.Context, admit func() error) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
	var reserved, measured int64
	meterLost := false
	lane, _ := ctx.Value(subtitlePassLaneKey{}).(*subtitlePassLane)
	check := func(ctx context.Context) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := admit(); err != nil {
			return err
		}
		if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
			return subtitlePassPolicyBlocked
		}
		if !p.matches(item) {
			return subtitlePassStubChanged
		}
		return nil
	}
	reserveMetered := func(bytes int64, willWake bool, sample func() (int64, bool)) error {
		if bytes <= 0 {
			return errSubtitlePassInvalid
		}
		if lane != nil {
			defer lane.leaveRateQueue()
		}
		var observed int64
		var unknown bool
		for {
			if err := check(ctx); err != nil {
				return err
			}
			if p.deps.storageReady != nil && !p.deps.storageReady() {
				return subtitlePassStorageUnavailable
			}
			observed, unknown = sample()
			if lane == nil {
				break
			}
			if err := lane.measured(observed, unknown); err != nil {
				return err
			}
			err := lane.reserve(ctx, head, row, bytes, willWake)
			if !errors.Is(err, errSubtitlePassWaitRate) {
				return err
			}
			if err := lane.waitForRate(ctx, int(bytes), willWake, func() error { return check(ctx) }); err != nil {
				return err
			}
		}
		if unknown || observed < measured {
			meterLost = true
			return subtitlePassMeterUnknown
		}
		measured = observed
		remaining := head.Limit - head.Spent
		overage := max(0, measured-reserved)
		if head.BudgetClosed || overage > remaining || bytes > remaining-overage {
			head.BudgetClosed = true
			return errSubtitlePassBudget
		}
		if s := p.schedule; s != nil {
			if err := s.permitPiece(bytes, willWake); err != nil {
				return err
			}
		}

		// A stopped or interrupted attempt keeps its full grant. Persist the
		// first attempt and each subsequent debit before the request can run.
		nextHead, nextRow := *head, *row
		if !head.InFlight {
			nextHead.InFlight = true
			nextRow.Tries++
		}
		nextHead.Charged += bytes
		nextHead.Spent += bytes
		if err := p.checkpoint(nextHead, index, nextRow, true); err != nil {
			return err
		}
		reserved += bytes
		*head, *row = nextHead, nextRow
		return nil
	}
	projection, attempt, err := p.deps.peers(ctx, item.key, warmup.DiskWarmup, subtitlePeerPassControls{
		reserve: func(bytes int64, willWake bool, observed int64, unknown bool) error {
			return reserveMetered(bytes, willWake, func() (int64, bool) { return observed, unknown })
		},
		reserveMetered: reserveMetered,
		check:          check,
		wake: func(ctx context.Context, activate func(context.Context) (<-chan struct{}, error)) error {
			if lane != nil {
				defer lane.releaseWake()
			}
			if err := check(ctx); err != nil {
				return err
			}
			if s := p.schedule; s != nil {
				return s.activate(ctx, item.key.hash, activate)
			}
			_, err := activate(ctx)
			return err
		},
	})
	if s := p.schedule; s != nil && attempt.UsedLive {
		s.existing.Add(1)
	}
	if errors.Is(err, errSubtitlePassCheckpoint) {
		return nil, attempt, err
	}
	if lane != nil {
		if err := lane.measured(attempt.Observed, attempt.Unknown || lane.reserved == 0 && attempt.Observed != 0); err != nil {
			return nil, attempt, err
		}
		return projection, attempt, err
	}
	observed, unknown := max(attempt.Observed, measured), attempt.Unknown || meterLost || attempt.Observed < measured
	if reserved == 0 && observed == 0 && !unknown {
		return projection, attempt, err
	}
	head.InFlight = false
	if reserved == 0 && observed != 0 {
		unknown = true
	}
	head.Observed = subtitlePassAdd(head.Observed, observed)
	head.Spent = subtitlePassAdd(head.Spent, max(0, observed-reserved))
	if head.Spent >= head.Limit {
		head.BudgetClosed = true
	}
	if unknown {
		head.Unknown = subtitlePassAdd(head.Unknown, 1)
		return nil, attempt, subtitlePassMeterUnknown
	}
	return projection, attempt, err
}

func subtitlePassAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}
