package daemon

import (
	"context"
	"errors"
	"math"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

type subtitlePassPause string

func (r subtitlePassPause) Error() string { return string(r) }

const (
	subtitlePassBusy               subtitlePassPause = "playback"
	subtitlePassEngineBusy         subtitlePassPause = "engine_busy"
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
	ctx, cancel := context.WithTimeout(job.ctx, subtitlePassScanLimit)
	defer cancel()
	items, census, err := p.deps.inventory(ctx, p.source, job.request.PerKind, job.request.Priority)
	if err != nil {
		return err
	}
	rows := make([]subtitlePassRow, 0, len(items))
	for _, item := range items {
		rows = append(rows, subtitlePassRow{Digest: item.digest, Kind: item.kind, Outcome: "pending"})
	}
	head.Census = census
	if err := p.store.replace(ctx, *head, rows); err != nil {
		return err
	}
	index := indexSubtitlePassItems(items)
	p.mu.Lock()
	p.head, p.rows, p.items = *head, rows, index
	p.resetCounts()
	job.started = true
	p.mu.Unlock()
	return nil
}

func (p *subtitlePass) restoreItems(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, subtitlePassScanLimit)
	defer cancel()
	items, _, err := p.deps.inventory(ctx, p.source, 0, nil)
	if err != nil {
		return err
	}
	p.items = indexSubtitlePassItems(items)
	return nil
}

func indexSubtitlePassItems(items []subtitlePassItem) map[[32]byte]subtitlePassItem {
	index := make(map[[32]byte]subtitlePassItem, len(items))
	for _, item := range items {
		index[item.digest] = item
	}
	return index
}

func (p *subtitlePass) runItems(job *subtitlePassJob, head *subtitlePassHead) error {
	for head.Cursor < len(p.rows) {
		if err := job.ctx.Err(); err != nil {
			return err
		}
		if err := p.admit(); err != nil {
			return err
		}
		index := head.Cursor
		row := p.rows[index]
		checked, err := p.runItem(job.ctx, head, index, &row)
		if errors.Is(err, errSubtitlePassCheckpoint) {
			return err
		}
		if err == nil {
			head.Cursor++
		}
		if err == nil || checked || head.Phase == subtitlePassPeers {
			if saveErr := p.checkpoint(*head, index, row, checked); saveErr != nil {
				return saveErr
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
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
	if head.InFlight {
		head.InFlight = false
		head.Unknown = subtitlePassAdd(head.Unknown, 1)
	}
	_ = p.checkpoint(head, -1, subtitlePassRow{}, false)
}

func (p *subtitlePass) admit() error {
	if p.mount.ctx.Err() != nil || !p.deps.current() {
		return subtitlePassMountChanged
	}
	if p.deps.busy() {
		return subtitlePassBusy
	}
	return nil
}

func (p *subtitlePass) runItem(parent context.Context, head *subtitlePassHead, index int, row *subtitlePassRow) (bool, error) {
	item, ok := p.items[row.Digest]
	if !ok || !p.matches(item) {
		p.itemOutcome(head, row, false, "replaced")
		return true, nil
	}
	limit := 4 * time.Second
	if head.Phase == subtitlePassPeers {
		limit = 20 * time.Second
	}
	ctx, finish := context.WithTimeout(parent, limit)
	defer finish()
	_, hit, err := p.deps.lookup(ctx, item.key)
	if err := parent.Err(); err != nil {
		return false, err
	}
	if !p.deps.current() {
		return false, subtitlePassMountChanged
	}
	if err != nil || ctx.Err() != nil {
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

	ctx, stop := p.watchItem(ctx, policy)
	defer stop()
	var projection *mkvfilter.Projection
	priorGrants := head.Charged
	if head.Phase == subtitlePassPeers {
		projection, err = p.preparePeer(ctx, head, index, row, item, policy)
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
		return true, subtitlePassEngineBusy
	}
	if cause := context.Cause(ctx); cause != nil {
		var pause subtitlePassPause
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
		case errors.Is(err, subtitlePassBusy), errors.Is(err, subtitlePassMountChanged):
			return true, err
		case errors.Is(err, torr.ErrStoredPieceUnavailable), errors.Is(err, errSubtitleLocalBudget),
			errors.Is(err, context.DeadlineExceeded):
			p.itemOutcome(head, row, false, "needs_data")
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
		case errors.Is(err, errSubtitlePlanDiskFull):
			return true, subtitlePassStorageFull
		case errors.Is(err, errSubtitlePlanDiskUnsupported):
			p.itemOutcome(head, row, false, "error")
		case errors.Is(err, subtitlePassMountChanged), errors.Is(context.Cause(ctx), subtitlePassMountChanged):
			return true, subtitlePassMountChanged
		case errors.Is(context.Cause(ctx), subtitlePassBusy):
			return true, subtitlePassBusy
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

func (p *subtitlePass) watchItem(parent context.Context, policy context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	var policyDone <-chan struct{}
	if policy != nil {
		policyDone = policy.Done()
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
			case <-ticker.C:
				if warmPolicyUnavailable.Load() {
					cancel(subtitlePassPolicyBlocked)
					return
				}
				if err := p.admit(); err != nil {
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

func (p *subtitlePass) preparePeer(ctx context.Context, head *subtitlePassHead, index int, row *subtitlePassRow, item subtitlePassItem, policy context.Context) (*mkvfilter.Projection, error) {
	var reserved int64
	reserve := func(bytes int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.admit(); err != nil {
			return err
		}
		if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
			return subtitlePassPolicyBlocked
		}
		if !p.matches(item) {
			return subtitlePassStubChanged
		}
		if bytes <= 0 {
			return errSubtitlePassInvalid
		}
		if head.BudgetClosed || bytes > head.Limit-head.Spent {
			head.BudgetClosed = true
			return errSubtitlePassBudget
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
	projection, observed, unknown, err := p.deps.peers(ctx, item.key, warmup.DiskWarmup, reserve)
	if errors.Is(err, errSubtitlePassCheckpoint) {
		return nil, err
	}
	if reserved == 0 && observed == 0 {
		return projection, err
	}
	head.InFlight = false
	if reserved == 0 && observed != 0 {
		unknown = true
	}
	if observed < 0 {
		observed, unknown = 0, true
	}
	head.Observed = subtitlePassAdd(head.Observed, observed)
	head.Spent = subtitlePassAdd(head.Spent, max(0, observed-reserved))
	if head.Spent >= head.Limit {
		head.BudgetClosed = true
	}
	if unknown {
		head.Unknown = subtitlePassAdd(head.Unknown, 1)
		return nil, subtitlePassMeterUnknown
	}
	return projection, err
}

func subtitlePassAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}
