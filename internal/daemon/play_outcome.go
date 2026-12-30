package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/warmup"
)

const (
	playFailedStart = iota
	playInterrupted
	playServed
	playShort
)

var playOutcomeNames = [...]string{"failed_start", "interrupted", "served", "short"}

// The read path only publishes counters and timestamps. Only a final FUSE
// reply advances playback. A short inner read can still end in EIO.
type playReads struct {
	body, deepBody                     atomic.Int64
	failures                           atomic.Int64
	lastFailure, lastProgress          atomic.Uint64
	firstDeepSuccess, firstDeepFailure atomic.Int64
	firstSwarm                         atomic.Int64

	// Serialize terminal observations in this interval only. Reads never
	// acquire plays.mu and the critical section never performs I/O.
	timingOrigin int64 // fixed before publication, independent of TTFF refreshes
	timingMu     sync.Mutex
	timeline     playTimeline
	lastBodyOff  int64
	hasBody      bool
	matched      atomic.Int64
}

// Order terminal FUSE results, independent of wall-clock changes and the
// order in which abandoned workers eventually supply failure evidence.
var playResultSeq atomic.Uint64

func (d *deliveryRequest) playResultOrder() uint64 {
	if d == nil {
		return playResultSeq.Add(1)
	}
	if order := d.resultOrder.Load(); order != 0 {
		return order
	}
	d.resultOrder.CompareAndSwap(0, playResultSeq.Add(1))
	return d.resultOrder.Load()
}

func latestResult(dst *atomic.Uint64, order uint64) {
	for old := dst.Load(); order > old; old = dst.Load() {
		if dst.CompareAndSwap(old, order) {
			return
		}
	}
}

func earliestRead(dst *atomic.Int64, at int64) {
	for old := dst.Load(); old == 0 || at < old; old = dst.Load() {
		if dst.CompareAndSwap(old, at) {
			return
		}
	}
}

func (s *TTFFSession) playInterval(d *deliveryRequest) *playCounters {
	if r := s.replay.Load(); r != nil {
		if !r.includes(d) {
			return nil
		}
		return &r.playCounters
	}
	return &s.playCounters
}

// A failed refill and the outer unfillable read are one failed FUSE request.
// The worker of a timed-out checked read can report its evidence asynchronously.
func (s *TTFFSession) notePlayFailure(ctx context.Context) {
	d, _ := ctx.Value(deliveryKey{}).(*deliveryRequest)
	s.noteReader(d)
	c := s.playInterval(d)
	if c == nil {
		return
	}
	p := &c.play
	if d != nil {
		if d.failed.Swap(true) {
			return
		}
		d.matchFailure(p)
		if s.deepRead(d.off) {
			earliestRead(&p.firstDeepFailure, d.startedAt)
		}
	}
	latestResult(&p.lastFailure, d.playResultOrder())
	p.failures.Add(1)
}

// The final reply and the worker supplying failure evidence may arrive
// in either order. Each calls this once. Only a match in the same interval
// can certify timing. A timeout alone never changes a failure counter.
func (d *deliveryRequest) matchFailure(p *playReads) {
	if !d.failureInterval.CompareAndSwap(nil, p) && d.failureInterval.Load() == p {
		p.matched.Add(1)
	}
}

func (d *deliveryRequest) finishFailure(timeout bool) {
	p := d.failureInterval.Load()
	if p == nil && timeout && d.owner != nil {
		if c := d.owner.playInterval(d); c != nil {
			p = &c.play
		}
	}
	if p == nil {
		return
	}
	// The existing outcome order may have been reserved on a failed
	// refill. Only timestamp the actual terminal reply here.
	p.timingMu.Lock()
	p.timeline.failure(playResultSeq.Add(1), playTimingAt(ttffNow()))
	p.timingMu.Unlock()
	d.matchFailure(p)
}

func (s *TTFFSession) deepRead(off int64) bool {
	return off >= ttffDeepReadOff || (s.size > 0 && off >= warmup.TailStart(s.size))
}

func (s *TTFFSession) notePlayDelivery(d *deliveryRequest, src ttffSource, n int64) {
	c := s.playInterval(d)
	if c == nil {
		return
	}
	if c != &s.playCounters {
		c.delivered[src].Add(n)
	}
	p := &c.play
	if s.deepRead(d.off) {
		earliestRead(&p.firstDeepSuccess, d.startedAt)
	}
	if src != srcFetchBlock && src != srcRACacheHit && src != srcRollingHit {
		return
	}
	// The warmup windows and a tail seek alone cannot establish progress.
	if tail := warmup.TailStart(s.size); tail > 0 && d.off >= tail {
		return
	}
	p.body.Add(n)
	if d.off >= ttffDeepReadOff {
		p.deepBody.Add(n)
	}
	p.timingMu.Lock()
	order := d.playResultOrder()
	latestResult(&p.lastProgress, order)
	if d.completedAt == 0 {
		d.completedAt = playTimingAt(ttffNow())
	}
	jumped := false
	if cfg := gc(); cfg != nil && p.hasBody {
		jumped = shouldInterruptForSeek(p.lastBodyOff, d.off, cfg.ReadAheadBudget) ||
			p.lastBodyOff == 0 && d.off > cfg.ReadAheadBudget
	}
	p.lastBodyOff, p.hasBody = d.off, true
	p.timeline.delivery(order, d.completedAt, n, d.off >= ttffDeepReadOff, jumped)
	p.timingMu.Unlock()
}

// playSummary contains no path, hash or viewer identity.
type playSummary struct {
	timingOrigin                       int64
	timeline                           playTimeline
	openedAt, firstSwarm               int64
	firstDeepSuccess, firstDeepFailure int64
	body, deepBody                     int64
	cache, fetched                     int64
	failures                           int64
	lastFailure, lastProgress          uint64
}

func earlierRead(a, b int64) int64 {
	if a == 0 || b > 0 && b < a {
		return b
	}
	return a
}

func (a *playSummary) merge(s *TTFFSession) {
	c, opened := &s.playCounters, s.openedAt.Load()
	if r := s.replay.Load(); r != nil {
		c, opened = &r.playCounters, r.openedAt
	}
	p, d := &c.play, c.delivered.snapshot()
	a.openedAt = earlierRead(a.openedAt, opened)
	a.timingOrigin = earlierRead(a.timingOrigin, p.timingOrigin)
	a.firstSwarm = earlierRead(a.firstSwarm, p.firstSwarm.Load())
	a.firstDeepSuccess = earlierRead(a.firstDeepSuccess, p.firstDeepSuccess.Load())
	a.firstDeepFailure = earlierRead(a.firstDeepFailure, p.firstDeepFailure.Load())
	a.cache += d.RAMBytes + d.RollingBytes + d.WarmupHeadBytes + d.WarmupTailBytes
	a.fetched += d.FetchBytes
	a.body += p.body.Load()
	a.deepBody += p.deepBody.Load()
	failures := p.failures.Load()
	a.failures += failures
	p.timingMu.Lock()
	interval := p.timeline
	p.timingMu.Unlock()
	if interval.failures != failures || p.matched.Load() != failures || p.timingOrigin <= 0 ||
		interval.startAt != 0 && interval.startAt < p.timingOrigin {
		interval.uncertain = true
	}
	a.timeline.merge(interval)
	a.lastFailure = max(a.lastFailure, p.lastFailure.Load())
	a.lastProgress = max(a.lastProgress, p.lastProgress.Load())
}

func (a playSummary) failureTiming() *playFailureTiming {
	return a.timeline.relative(a.timingOrigin, a.outcome() == playServed)
}

func (a playSummary) outcome() int {
	progress := playProgress(a.body, a.deepBody)
	if a.failures > 0 {
		if !progress {
			return playFailedStart
		}
		if a.lastFailure > a.lastProgress {
			return playInterrupted
		}
	}
	if progress {
		return playServed
	}
	return playShort
}

func (a playSummary) count() {
	outcome := a.outcome()
	playStats.outcomes[outcome].Add(1)
	playStats.failedReads.Add(a.failures)
	if a.firstDeepFailure > 0 && (a.firstDeepSuccess == 0 || a.firstDeepFailure < a.firstDeepSuccess) {
		playStats.deepFailures.Add(1)
	}
	if outcome == playFailedStart && a.cache > 0 && a.fetched == 0 {
		playStats.cacheFailures.Add(1)
	}
	if a.firstSwarm > 0 && a.openedAt > 0 {
		playStats.firstSwarm.Add(time.Duration(a.firstSwarm - a.openedAt))
	}
}
