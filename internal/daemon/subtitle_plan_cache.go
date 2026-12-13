package daemon

import (
	"container/list"
	"context"
	"sync"
	"time"

	"flodni/internal/mkvfilter"
)

const (
	subtitlePlanCacheLimit = 64
	subtitleParkedLimit    = 8
	subtitleParkedTTL      = 5 * time.Minute
)

type subtitleMount struct {
	ctx       context.Context
	cancel    context.CancelFunc
	plans     subtitlePlanCache
	disk      *subtitlePlanDisk
	warmOnAdd bool
}

func newSubtitleMount(enabled bool, stop <-chan struct{}) *subtitleMount {
	if !enabled {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &subtitleMount{
		ctx: ctx, cancel: cancel,
		plans: subtitlePlanCache{limit: subtitlePlanCacheLimit, mountCtx: ctx},
	}
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
		m.plans.stopParked()
	}()
	return m
}

// noteStoredPlan discards the idle parser for a confirmed persistent hit.
// The next open can load the saved plan. A live driver and memory plans keep
// their ownership.
func (m *subtitleMount) noteStoredPlan(key subtitleFileKey) {
	cache := &m.plans
	cache.mu.Lock()
	var parked *subtitlePreparation
	if entry := cache.parked[key]; entry != nil && cache.active[key] == nil {
		parked = cache.takeParked(entry)
	}
	cache.mu.Unlock()
	parked.close()
}

type subtitleFileKey struct {
	hash   string
	fileID int
	size   int64
}

type subtitleOutcome struct {
	projection *mkvfilter.Projection
	err        error
}

type subtitleAttempt struct {
	done          chan struct{}
	outcome       *subtitleOutcome
	ownerCanceled bool
}

type subtitleBuild struct {
	outcome       *subtitleOutcome
	ownerCanceled bool
	paused        *subtitlePreparation
}

type subtitleCacheEntry struct {
	key     subtitleFileKey
	outcome *subtitleOutcome
}

type subtitleParked struct {
	key         subtitleFileKey
	preparation *subtitlePreparation
	timer       *time.Timer
}

// subtitlePlanCache retains a bounded number of successful plans. An open handle
// keeps its outcome independently of eviction. Attempts share completion with
// current waiters. An idle parser has no driver and runs only on the next read.
type subtitlePlanCache struct {
	limit         int
	mountCtx      context.Context
	mu            sync.Mutex
	active        map[subtitleFileKey]*subtitleAttempt
	settled       map[subtitleFileKey]*list.Element
	recency       list.List
	parked        map[subtitleFileKey]*list.Element
	parkedRecency list.List
}

func (c *subtitlePlanCache) plan(ctx context.Context, handleDone <-chan struct{}, key subtitleFileKey, build func(*subtitlePreparation) subtitleBuild) *subtitleOutcome {
	var mountDone <-chan struct{}
	if c.mountCtx != nil {
		mountDone = c.mountCtx.Done()
	}
	for {
		if err := ctx.Err(); err != nil {
			return &subtitleOutcome{err: err}
		}
		select {
		case <-mountDone:
			return &subtitleOutcome{err: c.mountCtx.Err()}
		case <-handleDone:
			return &subtitleOutcome{err: context.Canceled}
		default:
		}

		c.mu.Lock()
		if entry := c.settled[key]; entry != nil {
			c.recency.MoveToFront(entry)
			result := entry.Value.(subtitleCacheEntry).outcome
			c.mu.Unlock()
			subtitleMetrics.cache[subtitleMemory][subtitleCacheHit].Add(1)
			return result
		}
		active := c.active[key]
		if active == nil {
			attempt := &subtitleAttempt{done: make(chan struct{})}
			var preparation *subtitlePreparation
			if entry := c.parked[key]; entry != nil {
				preparation = c.takeParked(entry)
			}
			if c.active == nil {
				c.active = make(map[subtitleFileKey]*subtitleAttempt)
			}
			c.active[key] = attempt
			c.mu.Unlock()

			subtitleMetrics.cache[subtitleMemory][subtitleCacheMiss].Add(1)
			result := build(preparation)
			attempt.outcome, attempt.ownerCanceled = result.outcome, result.ownerCanceled
			c.mu.Lock()
			delete(c.active, key)
			var discarded *subtitlePreparation
			if attempt.outcome.err == nil {
				c.remember(key, attempt.outcome)
			} else if result.paused != nil {
				discarded = c.park(key, result.paused)
			}
			close(attempt.done)
			c.mu.Unlock()
			discarded.close()
			return attempt.outcome
		}
		c.mu.Unlock()

		select {
		case <-active.done:
			if active.ownerCanceled {
				continue // a live read can take over when its peer's request ended
			}
			return active.outcome
		case <-ctx.Done():
			return &subtitleOutcome{err: ctx.Err()}
		case <-mountDone:
			return &subtitleOutcome{err: c.mountCtx.Err()}
		case <-handleDone:
			return &subtitleOutcome{err: context.Canceled}
		}
	}
}

// park and takeParked transfer ownership under the cache lock. Callers close
// evicted parsers after dropping the lock, so their unwinding is independent
// of the mount cache and any new driver taking over.
func (c *subtitlePlanCache) park(key subtitleFileKey, p *subtitlePreparation) *subtitlePreparation {
	if c.mountCtx == nil || c.mountCtx.Err() != nil {
		return p
	}
	if c.parked == nil {
		c.parked = make(map[subtitleFileKey]*list.Element)
	}
	parked := &subtitleParked{key: key, preparation: p}
	entry := c.parkedRecency.PushFront(parked)
	c.parked[key] = entry
	parked.timer = time.AfterFunc(subtitleParkedTTL, func() {
		c.expireParked(key, entry)
	})
	if c.parkedRecency.Len() > subtitleParkedLimit {
		return c.takeParked(c.parkedRecency.Back())
	}
	return nil
}

func (c *subtitlePlanCache) takeParked(entry *list.Element) *subtitlePreparation {
	parked := entry.Value.(*subtitleParked)
	parked.timer.Stop()
	delete(c.parked, parked.key)
	c.parkedRecency.Remove(entry)
	return parked.preparation
}

func (c *subtitlePlanCache) expireParked(key subtitleFileKey, entry *list.Element) {
	c.mu.Lock()
	var expired *subtitlePreparation
	if c.parked[key] == entry {
		expired = c.takeParked(entry)
	}
	c.mu.Unlock()
	expired.close()
}

func (c *subtitlePlanCache) stopParked() {
	c.mu.Lock()
	var parked []*subtitlePreparation
	for c.parkedRecency.Len() > 0 {
		parked = append(parked, c.takeParked(c.parkedRecency.Back()))
	}
	c.mu.Unlock()
	for _, p := range parked {
		p.close()
	}
}

// remember runs with the cache lock held, after the only active attempt for key.
func (c *subtitlePlanCache) remember(key subtitleFileKey, outcome *subtitleOutcome) {
	if c.settled == nil {
		c.settled = make(map[subtitleFileKey]*list.Element)
	}
	c.settled[key] = c.recency.PushFront(subtitleCacheEntry{key: key, outcome: outcome})
	if c.recency.Len() > max(c.limit, 1) {
		oldest := c.recency.Back()
		delete(c.settled, oldest.Value.(subtitleCacheEntry).key)
		c.recency.Remove(oldest)
	}
}
