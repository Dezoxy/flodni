package daemon

import (
	"context"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/promtext"
)

const (
	loanDemand = iota
	loanPump
	loanPrefetch
)

const (
	demandAhead = iota
	demandDirect
	demandSubtitle
)

var loanNames = [...]string{"demand", "pump", "prefetch"}
var demandNames = [...]string{"ahead", "direct", "subtitle"}

var fetchMetrics struct {
	buffers, discarded [len(loanNames)]atomic.Int64
	inFlight           [len(demandNames)]atomic.Int64
	initial, retries   atomic.Int64
}

// The pool can silently lose idle buffers at GC. Measure the capacity of
// loans while owned by readers, including the detached tail of a FetchAhead.
func borrowReadBuffer(holder int) *[]byte {
	b := readBufferPool.Get().(*[]byte)
	fetchMetrics.buffers[holder].Add(int64(cap(*b)))
	return b
}

func returnReadBuffer(holder int, b *[]byte) {
	fetchMetrics.buffers[holder].Add(-int64(cap(*b)))
	readBufferPool.Put(b)
}

func startDemand(kind, attempt int) {
	fetchMetrics.inFlight[kind].Add(1)
	if attempt == 0 {
		fetchMetrics.initial.Add(1)
	} else {
		fetchMetrics.retries.Add(1)
	}
}

// A direct demand fetch uses the caller's destination and owns no read buffer.
func fetchDemand(ctx context.Context, kind, attempt int, source subtitleFileKey, off int64, dst []byte) (int, error) {
	startDemand(kind, attempt)
	defer fetchMetrics.inFlight[kind].Add(-1)
	pm := demandSnapshot(source, off, len(dst))
	n, err := nativeBridge.FetchDemand(ctx, source.hash, source.fileID, source.size, off, dst)
	countEngineDemand(pm, off, n)
	return n, err
}

// An SSD tail miss uses the caller's destination and leaves the head pump alone.
func fetchTailDemand(ctx context.Context, source subtitleFileKey, off int64, dst []byte) (int, error) {
	startDemand(demandDirect, 0)
	defer fetchMetrics.inFlight[demandDirect].Add(-1)
	pm := demandSnapshot(source, off, len(dst))
	n, err := nativeBridge.FetchBlockContext(ctx, source.hash, source.fileID, off, dst)
	countEngineDemand(pm, off, n)
	return n, err
}

var dataSlotWaits torr.WaitMetrics

// Only foreground reads queue. Keep cancellation and admission in the same
// select even on the uncontended path. A nil timeout leaves the bound to ctx.
func acquireDataSlot(ctx context.Context, timeout <-chan time.Time) syscall.Errno {
	select {
	case masterDataSemaphore <- struct{}{}:
		return 0
	case <-ctx.Done():
		return syscall.EINTR
	default:
	}
	started := dataSlotWaits.Start()
	select {
	case masterDataSemaphore <- struct{}{}:
		dataSlotWaits.Finish(started, nil)
		return 0
	case <-ctx.Done():
		dataSlotWaits.Finish(started, ctx.Err())
		return syscall.EINTR
	case <-timeout:
		dataSlotWaits.Finish(started, context.DeadlineExceeded)
		return syscall.ETIMEDOUT
	}
}

func collectFetchProm(w *promtext.Writer) {
	var flights, discarded []promtext.Sample
	for i, name := range demandNames {
		flights = append(flights, promSample(fetchMetrics.inFlight[i].Load(), lbl("kind", name)))
	}
	for i, name := range loanNames {
		discarded = append(discarded, promSample(fetchMetrics.discarded[i].Load(), lbl("source", name)))
	}
	w.Gauge("flodni_demand_fetches_in_flight", "Outstanding demand fetches. Direct includes cold reads and SSD tail misses. Ahead fills count until their final callback releases the buffer.", flights...)
	w.Counter("flodni_demand_fetch_attempts_total", "Native demand calls, including probes. A retry counts only when the next call starts, including an ahead fallback after a direct tail fetch.",
		promSample(fetchMetrics.initial.Load(), lbl("attempt", "initial")),
		promSample(fetchMetrics.retries.Load(), lbl("attempt", "retry")))
	w.Counter("flodni_readahead_discarded_fills_total", "Nonempty fills rejected for RAM publication, once per fill even for repeated progressive writes. Includes short speculative results. Excludes later eviction.", discarded...)

	var waiters, counts, seconds []promtext.Sample
	for i, s := range [...]torr.WaitStats{dataSlotWaits.Snapshot(), torr.LifecycleWaitStats()} {
		resource := lbl("resource", [...]string{"data_slot", "wake_lifecycle"}[i])
		waiters = append(waiters, promSample(s.Waiters, resource))
		for j, name := range torr.WaitResultNames {
			result := lbl("result", name)
			counts = append(counts, promSample(s.Counts[j], resource, result))
			seconds = append(seconds, promtext.Sample{Value: time.Duration(s.Nanos[j]).Seconds(), Labels: []promtext.Label{resource, result}})
		}
	}
	w.Gauge("flodni_engine_waiters", "Callers queued for a temporary data slot or for lifecycle admission to a stored wake or final stream record check.", waiters...)
	w.Counter("flodni_engine_waits_total", "Completed contended waits by admission outcome, independent of subsequent read or wake failures.", counts...)
	w.Counter("flodni_engine_wait_seconds_total", "Cumulative seconds in completed contended waits, excluding time holding the resource.", seconds...)
}
