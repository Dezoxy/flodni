package usenet

import (
	"context"
	"slices"
	"time"

	"github.com/javi11/nntppool/v5"
)

const (
	prefetchDeadline  = 3 * time.Second
	maxPrefetchOwners = 64
)

// The provider schedules one speculative flight at a time. The NNTP pool
// may still drain an abandoned reply after its request returns. All mutable
// fields are protected by Provider.mu.
type prefetchFlight struct {
	id       string
	ctx      context.Context
	cancel   context.CancelFunc
	owners   []*prefetchOwner
	demand   int
	handoffs int
}

type prefetchOwner struct {
	done    <-chan struct{}
	stop    func() bool
	handoff bool
}

// Prefetch only uses spare capacity and remains available to callers without
// a reader lifecycle. Their interest expires with the provider or the flight.
func (p *Provider) Prefetch(id string) {
	p.PrefetchContext(p.lifetime, id)
}

// PrefetchContext registers one reader's interest in a speculative article.
// Duplicate hints from the same reader neither restart nor extend the flight.
func (p *Provider) PrefetchContext(ctx context.Context, id string) {
	if ctx.Err() != nil || !validMessageID(id) || !p.mu.TryLock() {
		return
	}
	defer p.mu.Unlock()
	if ctx.Err() != nil || p.lifetime.Err() != nil {
		return
	}
	if hint := p.hint; hint != nil {
		if hint.id == id && hint.ctx.Err() == nil {
			p.addPrefetchOwner(hint, ctx, false)
		}
		return
	}
	if p.warming != nil || p.statSweeps != 0 || p.waiting.Len() != 0 ||
		p.nonPlayback != 0 || p.active[id] || p.cached(id).Data != nil {
		return
	}

	transfer, cancel := context.WithTimeout(p.lifetime, prefetchDeadline)
	hint := &prefetchFlight{id: id, ctx: transfer, cancel: cancel}
	p.active[id] = true
	p.nonPlayback++
	p.hint = hint
	p.addPrefetchOwner(hint, ctx, false)
	p.background.Go(func() { p.runPrefetch(hint) })
}

func (p *Provider) runPrefetch(h *prefetchFlight) {
	defer p.finishPrefetch(h)
	p.mu.Lock()
	// A reader's Done channel can close before its AfterFunc is scheduled.
	// Recheck ownership at the transfer boundary, including demand that has
	// already adopted this article.
	live := h.demand > 0
	for _, owner := range h.owners {
		select {
		case <-owner.done:
		default:
			live = true
		}
	}
	p.mu.Unlock()
	if live {
		_, _ = p.transfer(h.ctx, h.id, nntppool.LaneBackground, MaxArticleBytes)
	}
}

// KeepPrefetch temporarily adopts a matching in-flight hint for a seek.
func (p *Provider) KeepPrefetch(ctx context.Context, needed func(string) bool) func() {
	if ctx.Err() != nil {
		return func() {}
	}
	hint := p.activePrefetch()
	if hint != nil && needed(hint.id) {
		return p.keepPrefetch(ctx, hint)
	}
	return func() {}
}

// activePrefetch identifies an existing flight without reserving any new work.
// The file's packed geometry is checked outside the provider lock.
func (p *Provider) activePrefetch() *prefetchFlight {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hint != nil && p.hint.ctx.Err() == nil {
		return p.hint
	}
	return nil
}

func (p *Provider) keepPrefetch(ctx context.Context, hint *prefetchFlight) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hint != hint || ctx.Err() != nil || hint.ctx.Err() != nil {
		return func() {}
	}
	if owner := p.addPrefetchOwner(hint, ctx, true); owner != nil {
		return func() { p.dropPrefetchOwner(hint, owner) }
	}
	return func() {}
}

// addPrefetchOwner expects mu locked. Done channels identify reader runs,
// including the one bounded legacy interest with no notification channel.
func (p *Provider) addPrefetchOwner(h *prefetchFlight, ctx context.Context, handoff bool) *prefetchOwner {
	if len(h.owners) >= maxPrefetchOwners {
		return nil
	}
	done := ctx.Done()
	if !handoff {
		for _, owner := range h.owners {
			if !owner.handoff && owner.done == done {
				return nil
			}
		}
	}
	owner := &prefetchOwner{done: done, handoff: handoff}
	if handoff {
		h.handoffs++
	}
	h.owners = append(h.owners, owner)
	if done != nil {
		p.background.Add(1)
		owner.stop = context.AfterFunc(ctx, func() {
			defer p.background.Done()
			p.dropPrefetchOwner(h, owner)
		})
	}
	return owner
}

func (p *Provider) dropPrefetchOwner(h *prefetchFlight, owner *prefetchOwner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hint != h {
		return
	}
	if i := slices.Index(h.owners, owner); i >= 0 {
		p.stopPrefetchOwner(owner)
		h.owners = slices.Delete(h.owners, i, i+1)
		if owner.handoff {
			h.handoffs--
		}
		h.cancelIfIdle()
	}
}

func (p *Provider) stopPrefetchOwner(owner *prefetchOwner) {
	if owner.stop != nil && owner.stop() {
		p.background.Done()
	}
}

func (p *Provider) finishPrefetch(h *prefetchFlight) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h.cancel()
	for _, owner := range h.owners {
		p.stopPrefetchOwner(owner)
	}
	h.owners = nil
	p.hint = nil
	delete(p.active, h.id)
	p.nonPlayback--
	p.wakeWaiters()
}

func (h *prefetchFlight) cancelIfIdle() {
	if h.demand == 0 && len(h.owners) == 0 {
		h.cancel()
	}
}

// A foreground read can already be waiting for this transfer. Only an
// unadopted hint can yield a maintenance slot to admission.
func (h *prefetchFlight) yield() {
	if h.demand == 0 && h.handoffs == 0 {
		h.cancel()
	}
}
