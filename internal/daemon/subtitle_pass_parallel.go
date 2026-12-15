package daemon

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"flodni/internal/library"
)

// One attempt can demand at most two full 16 MiB pieces' worth of bytes.
const subtitlePassLaneRoom = subtitleLocalPieceBytes
const subtitlePassParallelFirstPiece = 16 << 20

var errSubtitlePassWaitPeers = errors.New("maintenance needs outstanding peer measurements")
var errSubtitlePassViewing = errors.New("maintenance must switch to one viewing worker")

type subtitlePassLaneKey struct{}

type subtitlePassLane struct {
	pass               *subtitlePassParallel
	position, index    int
	hash               string
	reserved, observed int64
	unknown            bool
	steady             bool
	settled            bool
}

type subtitlePassParallel struct {
	p    *subtitlePass
	head *subtitlePassHead
	// Only business state and the atomic checkpoint transaction are serialized
	// here. Admission, peer, wake, lookup and projection I/O run outside it.
	mu            sync.Mutex
	lanes         map[int]*subtitlePassLane
	misses        map[string]int
	fatal         error
	cancel        context.CancelCauseFunc
	waking        *subtitlePassLane
	rateQueue     []*subtitlePassLane
	permitChanged chan struct{}
}

type subtitlePassLaneResult struct {
	position int
	err      error
}

type subtitlePassLaneRetry struct {
	forceWake bool
	backoffs  int
	blocked   bool
}

func (p *subtitlePass) runParallelItems(job *subtitlePassJob, head *subtitlePassHead) error {
	c := subtitlePassParallel{p: p, head: head, lanes: make(map[int]*subtitlePassLane), misses: make(map[string]int)}
	for offset := 0; offset < min(len(p.rows), head.Cursor+subtitlePassWindow); offset++ {
		if offset < head.Cursor || head.Ahead&(uint64(1)<<(offset-head.Cursor)) != 0 {
			index := subtitlePassVisitIndex(len(p.rows), offset, head.Sweep)
			p.recordPeerMiss(c.misses, head.Sweep, p.rows[index])
		}
	}
	retries := make(map[int]subtitlePassLaneRetry)
	cooldown := subtitlePassWaitNone
	for {
		if err := p.schedule.wait(job.ctx, 0, false, cooldown, p.admit); err != nil {
			return err
		}
		cooldown = subtitlePassWaitNone
		if head.Cursor == len(p.rows) {
			if !p.beginPeerRetry(head) {
				return nil
			}
			clear(c.misses)
			clear(retries)
			if err := p.checkpoint(*head, -1, subtitlePassRow{}, false); err != nil {
				return err
			}
			cooldown = subtitlePassWaitRetry
			continue
		}
		wait, err := c.runLanes(job.ctx, retries)
		if err != nil {
			return err
		}
		cooldown = wait
	}
}

func (c *subtitlePassParallel) runLanes(parent context.Context, retries map[int]subtitlePassLaneRetry) (int, error) {
	ctx, cancel := context.WithCancelCause(parent)
	c.cancel = cancel
	defer cancel(nil)
	p := c.p
	steady := p.schedule.steady.Load()
	completed := make(chan subtitlePassLaneResult, subtitlePassWorkerLimit)
	active := 0
	cooldown := subtitlePassWaitNone
	ticker := time.NewTicker(subtitlePassWaitPoll)
	defer ticker.Stop()
	for {
		changed := p.schedule.parallelSignal()
		if context.Cause(ctx) == nil {
			if err := p.admit(); err != nil {
				cancel(err)
			} else if !steady && p.schedule.steady.Load() {
				cancel(errSubtitlePassViewing)
			} else {
				steady = p.schedule.steady.Load()
			}
		}
		for context.Cause(ctx) == nil && cooldown == subtitlePassWaitNone {
			lane, head, row, deferred, err := c.next(steady, retries)
			if err != nil {
				cancel(err)
			}
			if lane == nil {
				break
			}
			active++
			retry := retries[lane.position]
			go func() {
				laneCtx := context.WithValue(ctx, subtitlePassLaneKey{}, lane)
				checked, err := p.runItem(laneCtx, &head, lane.index, &row, retry.forceWake, deferred, retry.backoffs >= 2)
				completed <- subtitlePassLaneResult{position: lane.position, err: lane.finish(head, row, checked, err)}
			}()
		}
		if active == 0 {
			if c.fatal != nil {
				return 0, c.fatal
			}
			cause := context.Cause(ctx)
			switch {
			case cause == nil, errors.Is(cause, errSubtitlePassViewing):
				return cooldown, nil
			case subtitlePassWaitFor(cause) != subtitlePassWaitNone:
				return cooldown, nil
			default:
				return 0, cause
			}
		}
		select {
		case result := <-completed:
			active--
			c.mu.Lock()
			delete(c.lanes, result.position)
			c.mu.Unlock()
			retry := retries[result.position]
			switch {
			case result.err == nil:
				delete(retries, result.position)
			case errors.Is(result.err, errSubtitlePassWaitWake):
				retry.forceWake = true
				retries[result.position] = retry
			case errors.Is(result.err, errSubtitlePassWaitPeers):
				retry.blocked = active > 0
				retries[result.position] = retry
			case errors.Is(result.err, errSubtitlePassWaitRate):
			case errors.Is(result.err, subtitlePassEngineBusy):
				retry.backoffs++
				retries[result.position] = retry
				cooldown = subtitlePassWaitEngine
			}
			if active == 0 || !errors.Is(result.err, errSubtitlePassWaitPeers) {
				for pos, retry := range retries {
					if retry.blocked {
						retry.blocked = false
						retries[pos] = retry
					}
				}
			}
		case <-changed:
		case <-ticker.C:
		}
	}
}

func (c *subtitlePassParallel) next(steady bool, retries map[int]subtitlePassLaneRetry) (*subtitlePassLane, subtitlePassHead, subtitlePassRow, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var empty subtitlePassRow
	head := *c.head
	if c.fatal != nil || len(c.lanes) >= subtitlePassWorkerLimit {
		return nil, head, empty, false, c.fatal
	}
	if len(c.lanes) > 0 {
		remaining := head.Limit - head.Spent
		if steady || head.BudgetClosed || remaining < subtitlePassLaneRoom {
			return nil, head, empty, false, nil
		}
		for _, lane := range c.lanes {
			if !lane.settled {
				remaining -= max(0, max(lane.observed, subtitlePassLaneRoom)-lane.reserved)
				if remaining < subtitlePassLaneRoom {
					return nil, head, empty, false, nil
				}
			}
		}
	}
	p := c.p
	// The reverse sweep omits rows whose first attempt already succeeded.
	// Skip a contiguous prefix in one checkpoint, keeping the masks relative.
	for head.Cursor < len(p.rows) && head.Sweep == 1 && head.Pending&1 == 0 && c.lanes[head.Cursor] == nil {
		index := subtitlePassVisitIndex(len(p.rows), head.Cursor, head.Sweep)
		if subtitlePassRetryRow(p.rows[index]) {
			break
		}
		head.advanceParallelCursor()
	}
	if head.Cursor != c.head.Cursor {
		if err := p.checkpoint(head, -1, empty, false); err != nil {
			c.fail(err)
			return nil, head, empty, false, err
		}
		*c.head = head
	}
	seen := make(map[string]bool)
	for _, lane := range c.lanes {
		seen[lane.hash] = true
	}
	for pos := head.Cursor; pos < min(len(p.rows), head.Cursor+subtitlePassWindow); pos++ {
		index := subtitlePassVisitIndex(len(p.rows), pos, head.Sweep)
		row := p.rows[index]
		if head.Ahead&(uint64(1)<<(pos-head.Cursor)) != 0 || head.Sweep == 1 && !subtitlePassRetryRow(row) {
			continue
		}
		item, found := p.items[row.Digest]
		hash := library.CanonicalHash(item.key.hash)
		if !found {
			hash = string(row.Digest[:])
		}
		if seen[hash] {
			continue
		}
		seen[hash] = true
		if retries[pos].blocked {
			continue
		}
		lane := &subtitlePassLane{pass: c, position: pos, index: index, hash: hash, steady: steady}
		c.lanes[pos] = lane
		return lane, head, row, c.misses[hash] >= 2, nil
	}
	return nil, head, empty, false, nil
}

func (h *subtitlePassHead) advanceParallelCursor() {
	h.Cursor++
	h.Pending >>= 1
	h.Ahead >>= 1
	for h.Ahead&1 != 0 {
		h.Cursor++
		h.Pending >>= 1
		h.Ahead >>= 1
	}
}

func (c *subtitlePassParallel) fail(err error) {
	if c.fatal == nil || errors.Is(err, errSubtitlePassCheckpoint) ||
		errors.Is(err, subtitlePassMeterUnknown) && !errors.Is(c.fatal, errSubtitlePassCheckpoint) {
		c.fatal = err
	}
	c.cancel(err)
}

func (l *subtitlePassLane) measured(observed int64, unknown bool) error {
	c := l.pass
	c.mu.Lock()
	defer c.mu.Unlock()
	if unknown || observed < l.observed {
		l.unknown = true
		c.fail(subtitlePassMeterUnknown)
	}
	l.observed = max(l.observed, observed)
	if l.unknown {
		return subtitlePassMeterUnknown
	}
	return nil
}

func (l *subtitlePassLane) reserve(ctx context.Context, local *subtitlePassHead, row *subtitlePassRow, bytes int64, wake bool) error {
	c := l.pass
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	next := *c.head
	remaining := next.Limit - next.Spent
	overage := max(0, l.observed-l.reserved)
	if next.BudgetClosed || overage > remaining || bytes > remaining-overage {
		// With other outstanding lanes the available bytes can only shrink,
		// but their own settlements must still be accounted for before finish.
		local.BudgetClosed = true
		return errSubtitlePassBudget
	}
	available := remaining - overage - bytes
	// Actual reported overage constrains every grant. Only a new attempt
	// holds room for other lanes' possible future pieces.
	for _, other := range c.lanes {
		if other != l && !other.settled {
			available -= max(0, other.observed-other.reserved)
			if available < 0 {
				local.BudgetClosed = true
				return errSubtitlePassBudget
			}
		}
	}
	if l.reserved == 0 {
		for _, other := range c.lanes {
			if other != l && !other.settled {
				available -= max(0, subtitlePassLaneRoom-max(other.observed, other.reserved))
				if available < 0 {
					return errSubtitlePassWaitPeers
				}
			}
		}
	}
	if wake && c.waking != nil && c.waking != l {
		// An unpaid attempt can return to preflight without spending its
		// read window on wake spacing. A paid attempt keeps its deadline.
		if l.reserved == 0 {
			return errSubtitlePassWaitWake
		}
		return errSubtitlePassWaitRate
	}
	if len(c.rateQueue) > 0 && c.rateQueue[0] != l {
		l.queueForRate()
		return errSubtitlePassWaitRate
	}
	if err := c.p.schedule.permitPiece(bytes, wake); err != nil {
		if errors.Is(err, errSubtitlePassWaitRate) {
			l.queueForRate()
		}
		return err
	}
	bit := uint64(1) << (l.position - next.Cursor)
	nextRow := *row
	if next.Pending&bit == 0 {
		next.Pending |= bit
		next.InFlight = true
		nextRow.Tries++
	}
	next.Charged += bytes
	next.Spent += bytes
	if err := c.p.checkpoint(next, l.index, nextRow, true); err != nil {
		c.fail(err)
		return err
	}
	*c.head, *row = next, nextRow
	local.Charged += bytes
	l.reserved += bytes
	if wake {
		c.waking = l
	}
	return nil
}

// A lane keeps its original attempt while waiting for the global piece
// bucket. Prefer already charged attempts to new attempts, FIFO within
// each group. No coordinator lock is held during the wait.
func (l *subtitlePassLane) queueForRate() {
	c := l.pass
	if slices.Contains(c.rateQueue, l) {
		return
	}
	first := len(c.rateQueue)
	if l.reserved != 0 {
		for i, waiting := range c.rateQueue {
			if waiting.reserved == 0 {
				first = i
				break
			}
		}
	}
	c.rateQueue = slices.Insert(c.rateQueue, first, l)
}

func (l *subtitlePassLane) waitForRate(ctx context.Context, bytes int, wake bool, check func() error) error {
	c := l.pass
	for {
		c.mu.Lock()
		wakeFree := !wake || c.waking == nil || c.waking == l
		rateTurn := len(c.rateQueue) == 0 || c.rateQueue[0] == l
		if wakeFree && rateTurn {
			c.mu.Unlock()
			return c.p.schedule.wait(ctx, bytes, wake, subtitlePassWaitNone, check)
		}
		if c.permitChanged == nil {
			c.permitChanged = make(chan struct{})
		}
		changed := c.permitChanged
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-changed:
		}
	}
}

func (l *subtitlePassLane) leaveRateQueue() {
	c := l.pass
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.Index(c.rateQueue, l); i >= 0 {
		c.rateQueue = slices.Delete(c.rateQueue, i, i+1)
		if i == 0 {
			c.signalPermitChange()
		}
	}
}

func (c *subtitlePassParallel) signalPermitChange() {
	if c.permitChanged != nil {
		close(c.permitChanged)
		c.permitChanged = nil
	}
}

func (l *subtitlePassLane) releaseWake() {
	c := l.pass
	c.mu.Lock()
	defer c.mu.Unlock()
	l.releaseWakeLocked()
}

func (l *subtitlePassLane) releaseWakeLocked() {
	c := l.pass
	if c.waking == l {
		c.waking = nil
		c.signalPermitChange()
	}
}

func (l *subtitlePassLane) finish(local subtitlePassHead, row subtitlePassRow, checked bool, err error) error {
	c := l.pass
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		l.settled = true
		l.releaseWakeLocked()
	}()
	if errors.Is(c.fatal, errSubtitlePassCheckpoint) {
		return c.fatal
	}
	if l.unknown {
		err = subtitlePassMeterUnknown
	}
	if err != nil && subtitlePassWaitFor(err) == subtitlePassWaitNone &&
		!errors.Is(err, errSubtitlePassWaitRate) && !errors.Is(err, errSubtitlePassWaitWake) &&
		!errors.Is(err, errSubtitlePassWaitPeers) && !errors.Is(err, errSubtitlePassViewing) && !errors.Is(err, context.Canceled) {
		c.fail(err)
	}
	next := *c.head
	bit := uint64(1) << (l.position - next.Cursor)
	next.Pending &^= bit
	next.InFlight = next.Pending != 0
	next.Observed = subtitlePassAdd(next.Observed, l.observed)
	next.Spent = subtitlePassAdd(next.Spent, max(0, l.observed-l.reserved))
	next.BudgetClosed = next.BudgetClosed || local.BudgetClosed || next.Spent >= next.Limit
	if l.unknown {
		next.Unknown = subtitlePassAdd(next.Unknown, 1)
	}
	if err == nil {
		if bit == 1 {
			next.advanceParallelCursor()
		} else {
			next.Ahead |= bit
		}
	}
	if err == nil || checked || l.reserved != 0 || l.observed != 0 || l.unknown {
		if failure := c.p.checkpoint(next, l.index, row, checked); failure != nil {
			c.fail(failure)
			return failure
		}
		*c.head = next
		if err == nil {
			c.p.recordPeerMiss(c.misses, next.Sweep, row)
		}
	}
	return err
}
