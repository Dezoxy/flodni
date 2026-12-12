package daemon

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"flodni/internal/library"
	"flodni/internal/promtext"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

var warmPolicies atomic.Pointer[library.WarmPolicies]

// Policy load failure stops automatic warming because the existing cold releases
// are unknown. Explicitly running without a state DB retains the normal defaults.
var warmPolicyUnavailable atomic.Bool

var coldRelease = func(hash string) bool { return warmPolicies.Load().Cold(hash) }

type warmWork struct {
	context context.Context
	cancel  context.CancelCauseFunc
}

var warmWorkMu sync.Mutex
var warmWorkByHash = map[string]warmWork{}

var coldWarmContext = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// backgroundWarmContext snapshots a release's policy for work that may outlive
// the request which queued it. Switching a release to normal does not revive
// any of its former contexts.
func backgroundWarmContext(hash string) context.Context {
	hash = strings.ToLower(hash)
	warmWorkMu.Lock()
	defer warmWorkMu.Unlock()
	if warmPolicyUnavailable.Load() || coldRelease(hash) {
		return coldWarmContext
	}
	if warmPolicies.Load() == nil {
		return nil
	}
	work, ok := warmWorkByHash[hash]
	if !ok {
		work.context, work.cancel = context.WithCancelCause(context.Background())
		warmWorkByHash[hash] = work
	}
	return work.context
}

func warmContextBlocked(ctx context.Context) bool { return ctx != nil && ctx.Err() != nil }

// warmPolicyChanged runs after the policy store publishes a change. Removing
// work from the queue here leaves already-cached windows and file records alone.
func warmPolicyChanged(hash string, cold bool) {
	if !cold {
		return
	}
	hash = strings.ToLower(hash)
	invalidateWarmWork(hash, nil)
	addWarmer.DiscardBlocked(hash)
	catchupFiles.forget(hash)
}

func invalidateWarmWork(hash string, cause error) {
	hash = strings.ToLower(hash)
	warmWorkMu.Lock()
	if work, ok := warmWorkByHash[hash]; ok {
		work.cancel(cause)
		delete(warmWorkByHash, hash)
	}
	warmWorkMu.Unlock()
}

func warmReleaseRemoved(hash string) {
	invalidateWarmWork(hash, warmup.ErrWarmWorkRemoved)
	catchupFiles.forget(strings.ToLower(hash))
}

const triggerTail = "tail"

var warmPolicySkipTriggers = [...]string{warmer.Trigger, warmer.TriggerCatchup, warmer.TriggerNext, triggerTail}

var warmPolicySkips = map[string]*atomic.Int64{
	warmer.Trigger:        new(atomic.Int64),
	warmer.TriggerCatchup: new(atomic.Int64),
	warmer.TriggerNext:    new(atomic.Int64),
	triggerTail:           new(atomic.Int64),
}

func countWarmPolicySkip(trigger string, files int) {
	if !warmPolicyUnavailable.Load() {
		warmPolicySkips[trigger].Add(int64(files))
	}
}

func collectWarmPolicyProm(w *promtext.Writer) {
	w.Gauge("flodni_warm_policy_cold_files",
		"Library media files with explicit cold warming policy, counted once per release and torrent file index.",
		promSample(warmPolicies.Load().ColdFiles()))
	s := make([]promtext.Sample, 0, len(warmPolicySkipTriggers))
	for _, trigger := range warmPolicySkipTriggers {
		s = append(s, promSample(warmPolicySkips[trigger].Load(), lbl("trigger", trigger)))
	}
	w.Counter("flodni_warm_policy_skipped_total",
		"Automatic file warming work skipped or cancelled by cold release policy, by trigger.",
		s...)
}
