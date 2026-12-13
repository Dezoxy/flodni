package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/promtext"
	"flodni/internal/warmup"
)

type subtitleWarmOutcome int

const (
	subtitleWarmReady subtitleWarmOutcome = iota
	subtitleWarmCached
	subtitleWarmDisabled
	subtitleWarmUnavailable
	subtitleWarmPolicy
	subtitleWarmReplaced
	subtitleWarmBusy
	subtitleWarmCanceled
	subtitleWarmLocalMiss
	subtitleWarmBudget
	subtitleWarmFailed
	subtitleWarmOutcomes
	subtitleWarmProceed = subtitleWarmOutcomes
)

var subtitleWarmLabels = [subtitleWarmOutcomes]string{
	"ready", "cached", "disabled", "unavailable", "policy", "replaced", "busy", "canceled", "local_miss", "budget", "failed",
}

func (o subtitleWarmOutcome) Error() string {
	if o < 0 || o >= subtitleWarmOutcomes {
		return "unknown subtitle warm-on-add outcome"
	}
	return subtitleWarmLabels[o]
}

var subtitleWarmStats [subtitleWarmOutcomes]atomic.Int64

const (
	subtitleWarmPoll  = 100 * time.Millisecond
	subtitleWarmLimit = 4 * time.Second // local parsing and the bounded disk operation
)

// subtitleWarmAdd runs on the add worker after a successful media fill. One
// candidate at a time may verify local metadata. A second worker may wait for
// that slot while its release remains eligible.
type subtitleWarmAdd struct {
	slot    chan struct{}
	stop    <-chan struct{}
	prepare func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error)
}

func newSubtitleWarmAdd(stop <-chan struct{}) *subtitleWarmAdd {
	return &subtitleWarmAdd{slot: make(chan struct{}, 1), stop: stop, prepare: prepareSubtitleLocally}
}

func (w *subtitleWarmAdd) afterFill(k warmup.FileKey, size int64, path string, stop func() bool) {
	var mount *subtitleMount
	if app != nil {
		mount = app.subtitlePlanMount.Load()
	}
	key := subtitleFileKey{hash: library.CanonicalHash(k.Hash), fileID: k.FileIdx, size: size}
	outcome := w.run(mount, key, path, stop)
	subtitleWarmStats[outcome].Add(1)
}

func (w *subtitleWarmAdd) run(mount *subtitleMount, key subtitleFileKey, path string, stop func() bool) subtitleWarmOutcome {
	if mount == nil || !mount.warmOnAdd {
		return subtitleWarmDisabled
	}
	if mount.disk == nil {
		return subtitleWarmUnavailable
	}
	base, finish := context.WithTimeout(mount.ctx, subtitleWarmLimit)
	defer finish()
	source := physicalSourcePath
	matches := func() bool {
		return library.MatchesSubtitleStub(source, path, key.hash, key.fileID, key.size)
	}
	if _, ok := subtitlePlanKeyDigest(key); !ok || key.size < 4 || !strings.EqualFold(".mkv", filepath.Ext(path)) {
		return subtitleWarmReplaced
	}

	policy := backgroundWarmContext(key.hash)
	var policyDone <-chan struct{}
	if policy != nil {
		policyDone = policy.Done()
	}
	check := func() subtitleWarmOutcome {
		if outcome := w.checkMount(mount, policy); outcome != subtitleWarmProceed {
			return outcome
		}
		if playbackOpen() || hasForegroundSubtitleAttempt(mount) {
			return subtitleWarmBusy
		}
		if stop != nil && stop() {
			return subtitleWarmCanceled
		}
		return subtitleWarmProceed
	}
	if outcome := check(); outcome != subtitleWarmProceed {
		return outcome
	}
	if err := base.Err(); err != nil {
		return subtitleWarmError(base, err)
	}
	if !matches() {
		return subtitleWarmReplaced
	}

	ctx, cancel := context.WithCancelCause(base)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		poll := time.NewTicker(subtitleWarmPoll)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.stop:
				cancel(subtitleWarmCanceled)
				return
			case <-policyDone:
				cancel(subtitleWarmPolicy)
				return
			case <-poll.C:
				if outcome := check(); outcome != subtitleWarmProceed {
					cancel(outcome)
					return
				}
			}
		}
	}()
	// All watcher activity ends before the add callback returns.
	defer func() {
		cancel(nil)
		<-finished
	}()

	select {
	case w.slot <- struct{}{}:
		defer func() { <-w.slot }()
	case <-ctx.Done():
		return subtitleWarmError(ctx, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return subtitleWarmError(ctx, err)
	}
	if outcome := check(); outcome != subtitleWarmProceed {
		return outcome
	}
	if !matches() {
		return subtitleWarmReplaced
	}
	if _, hit, err := mount.disk.lookupStored(ctx, key); err != nil {
		return subtitleWarmError(ctx, err)
	} else if hit {
		mount.noteStoredPlan(key)
		return subtitleWarmCached
	}

	projection, err := w.prepare(ctx, key, warmup.DiskWarmup)
	if err != nil {
		return subtitleWarmError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return subtitleWarmError(ctx, err)
	}
	if outcome := check(); outcome != subtitleWarmProceed {
		return outcome
	}
	if !matches() {
		return subtitleWarmReplaced
	}
	if err := mount.disk.persistVerifiedIf(ctx, key, projection, func(ctx context.Context) error {
		// The disk worker may have waited in its queue. Use only atomic state,
		// context cancellation and one bounded local stub check on that worker.
		if outcome := w.checkMount(mount, policy); outcome != subtitleWarmProceed {
			return outcome
		}
		if !matches() {
			return subtitleWarmReplaced
		}
		return ctx.Err()
	}); err != nil {
		return subtitleWarmError(ctx, err)
	}
	mount.noteStoredPlan(key)
	return subtitleWarmReady
}

func (w *subtitleWarmAdd) checkMount(mount *subtitleMount, policy context.Context) subtitleWarmOutcome {
	select {
	case <-w.stop:
		return subtitleWarmCanceled
	default:
	}
	if mount.ctx.Err() != nil {
		return subtitleWarmCanceled
	}
	if warmPolicyUnavailable.Load() || warmContextBlocked(policy) {
		return subtitleWarmPolicy
	}
	// The persistence and preparation switches belong to this mount. Warm
	// on add itself can also be disabled while the mount remains in use.
	c := gc()
	if app == nil || app.subtitlePlanMount.Load() != mount || c == nil || !c.PrepareSubtitlePlansOnAdd || !c.WarmOnAdd || c.WarmupDir == "" {
		return subtitleWarmDisabled
	}
	return subtitleWarmProceed
}

func hasForegroundSubtitleAttempt(mount *subtitleMount) bool {
	mount.plans.mu.Lock()
	defer mount.plans.mu.Unlock()
	return len(mount.plans.active) != 0
}

func subtitleWarmError(ctx context.Context, err error) subtitleWarmOutcome {
	if outcome, ok := context.Cause(ctx).(subtitleWarmOutcome); ok {
		return outcome
	}
	var outcome subtitleWarmOutcome
	switch {
	case errors.As(err, &outcome):
		return outcome
	case errors.Is(err, context.Canceled):
		return subtitleWarmCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, errSubtitleLocalBudget):
		return subtitleWarmBudget
	case errors.Is(err, torr.ErrStoredPieceUnavailable):
		return subtitleWarmLocalMiss
	case errors.Is(err, errSubtitlePlanDiskUnavailable):
		return subtitleWarmUnavailable
	default:
		return subtitleWarmFailed
	}
}

func collectSubtitleWarmAdd(w *promtext.Writer) {
	samples := make([]promtext.Sample, 0, len(subtitleWarmLabels))
	for outcome, name := range subtitleWarmLabels {
		samples = append(samples, promSample(subtitleWarmStats[outcome].Load(), lbl("outcome", name)))
	}
	w.Counter("flodni_subtitle_warm_add_total",
		"Local subtitle plan preparation outcomes after successful warm-on-add fills.", samples...)
}
