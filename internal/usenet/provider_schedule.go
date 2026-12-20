package usenet

import (
	"container/list"
	"context"

	"github.com/javi11/nntppool/v5"
)

type articleWaiter struct {
	id   string
	lane nntppool.Lane
}

// acquire returns a cached article or reserves the slot for one fetch of id.
// The waiting request owns its queue entry, so cancellation needs no worker.
func (p *Provider) acquire(ctx context.Context, id string, lane nntppool.Lane) (Article, payloadSource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var waiter *list.Element
	var joined *prefetchFlight
	defer func() {
		if joined != nil {
			joined.demand--
			joined.cancelIfIdle()
		}
		if waiter != nil {
			p.waiting.Remove(waiter)
			p.wakeWaiters()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return Article{}, sourceUnknown, err
		}
		if err := p.lifetime.Err(); err != nil {
			return Article{}, sourceUnknown, err
		}
		if p.warming != nil {
			p.warming(errWindowPaused)
		}
		if hit := p.cached(id); hit.Data != nil {
			if waiter != nil {
				// This request waited for a shared download, even though
				// the result now lives in the cache.
				return hit, sourceUnknown, nil
			}
			return hit, sourceRAM, nil
		}
		if waiter == nil {
			waiter = p.waiting.PushBack(articleWaiter{id, lane})
		}
		if hint := p.hint; hint != nil && hint.ctx.Err() == nil {
			switch {
			case hint.id == id && joined != hint:
				if joined != nil {
					joined.demand--
				}
				hint.demand++
				joined = hint
			case lane == nntppool.LaneNormal && p.nonPlayback >= p.maintenanceSlots():
				hint.yield()
			}
		}
		if p.nextWaiter() == waiter {
			p.active[id] = true
			if lane != nntppool.LanePriority {
				p.nonPlayback++
			}
			return Article{}, sourceNetwork, nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		case <-p.lifetime.Done():
		}
		p.mu.Lock()
	}
}

// nextWaiter chooses the oldest ready playback request, then the oldest
// ready admission. An ID already in flight must not block other viewers.
// Caller holds mu.
func (p *Provider) nextWaiter() *list.Element {
	playbackAvailable := len(p.active)-p.nonPlayback < p.playbackSlots()
	maintenanceAvailable := p.nonPlayback < p.maintenanceSlots()
	var admission *list.Element
	for queued := p.waiting.Front(); queued != nil; queued = queued.Next() {
		waiter := queued.Value.(articleWaiter)
		if p.active[waiter.id] || p.cached(waiter.id).Data != nil {
			continue
		}
		if waiter.lane == nntppool.LanePriority {
			if playbackAvailable {
				return queued
			}
			continue
		}
		if admission == nil && maintenanceAvailable {
			admission = queued
		}
	}
	return admission
}

func (p *Provider) release(id string, lane nntppool.Lane) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, id)
	if lane != nntppool.LanePriority {
		p.nonPlayback--
	}
	p.wakeWaiters()
}

// wakeWaiters is called with mu held after changing scheduling state.
func (p *Provider) wakeWaiters() {
	close(p.changed)
	p.changed = make(chan struct{})
}
