package daemon

import (
	"container/list"
	"context"
	"sync"

	"flodni/internal/mkvfilter"
)

const subtitlePlanCacheLimit = 64

type subtitleMount struct {
	ctx    context.Context
	cancel context.CancelFunc
	plans  subtitlePlanCache
}

func newSubtitleMount(enabled bool, stop <-chan struct{}) *subtitleMount {
	if !enabled {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return &subtitleMount{
		ctx: ctx, cancel: cancel,
		plans: subtitlePlanCache{limit: subtitlePlanCacheLimit, mountCtx: ctx},
	}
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

type subtitleCacheEntry struct {
	key     subtitleFileKey
	outcome *subtitleOutcome
}

// subtitlePlanCache retains a bounded number of successful plans. An open handle
// keeps its outcome independently of eviction. Attempts share completion with
// current waiters, and the cache stores only the immutable result after success.
type subtitlePlanCache struct {
	limit    int
	mountCtx context.Context
	mu       sync.Mutex
	active   map[subtitleFileKey]*subtitleAttempt
	settled  map[subtitleFileKey]*list.Element
	recency  list.List
}

func (c *subtitlePlanCache) plan(ctx context.Context, handleDone <-chan struct{}, key subtitleFileKey, build func() (*subtitleOutcome, bool)) *subtitleOutcome {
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
			return result
		}
		active := c.active[key]
		if active == nil {
			attempt := &subtitleAttempt{done: make(chan struct{})}
			if c.active == nil {
				c.active = make(map[subtitleFileKey]*subtitleAttempt)
			}
			c.active[key] = attempt
			c.mu.Unlock()

			attempt.outcome, attempt.ownerCanceled = build()
			c.mu.Lock()
			delete(c.active, key)
			if attempt.outcome.err == nil {
				c.remember(key, attempt.outcome)
			}
			close(attempt.done)
			c.mu.Unlock()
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
