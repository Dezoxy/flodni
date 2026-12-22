package daemon

import (
	"context"
	"sync"
	"time"
)

// Only a resolved source open when the webhook arrived can vouch for a
// normal match. The early-start handoff has already verified its exact
// handle. A generation is shared by reopens of the same source but
// changes on replacement, even if the original file later returns.
func redialGeneration(path string, received time.Time, early *MkvHandle) uint64 {
	if cfg := gc(); cfg == nil || !cfg.RedialDroppedPeer {
		return 0
	}
	if early != nil {
		if early.ram == nil {
			return 0
		}
		return early.ram.Generation()
	}
	var generation uint64
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		// The body may have been parsed while a cold or late open
		// resolved. Never wait for resolution on the webhook path.
		if h.path != path || h.openedAt.After(received) || h.released.Load() || h.ram == nil || !h.mu.TryLock() {
			return true
		}
		resolved := h.hash != "" && h.fileID > 0 && !h.forceClosed && !h.resolvedAt.After(received)
		h.mu.Unlock()
		if resolved {
			generation = h.ram.Generation()
		}
		return generation == 0
	})
	return generation
}

// One token per synchronous media wait, including concurrent reads on
// the same handle. A detached fill outlives the read and owns no token.
var redialWaits sync.Map // *redialWait -> struct{}

type redialWait struct {
	ctx    context.Context
	h      *MkvHandle
	source subtitleFileKey
	state  *PlaybackState
}

func (h *MkvHandle) beginRedialWait(ctx context.Context, source subtitleFileKey, probe bool) *redialWait {
	if !gc().RedialDroppedPeer || probe || source.hash == "" || source.fileID <= 0 || ctx.Err() != nil {
		return nil
	}
	// A play webhook may arrive while the first read is waiting. Pin the
	// state now so a replacement at this path cannot confirm the old read.
	v, _ := app.playbackRegistry.Load(h.path)
	ps, _ := v.(*PlaybackState)
	if ps == nil {
		return nil
	}
	w := &redialWait{ctx: ctx, h: h, source: source, state: ps}
	redialWaits.Store(w, struct{}{})
	return w
}

func (w *redialWait) end() {
	if w != nil {
		redialWaits.Delete(w)
	}
}

// Called outside engine locks. The cached hash-wide confirmation can
// belong to a different file of the same pack, so check the live reader.
func redialPlaybackWaiting(hash string) bool {
	if !gc().RedialDroppedPeer || hash == "" {
		return false
	}
	found := false
	redialWaits.Range(func(key, _ any) bool {
		w := key.(*redialWait)
		found = w.source.hash == hash && w.current()
		return !found
	})
	return found
}

func (w *redialWait) current() bool {
	h, src, ps := w.h, w.source, w.state
	if h.shadowsActivePlayer() || h.ram == nil {
		return false
	}
	h.mu.Lock()
	same := !h.forceClosed && h.hash == src.hash && h.fileID == src.fileID && h.size == src.size
	h.mu.Unlock()
	if !same {
		return false
	}
	ps.mu.RLock()
	generation := ps.redialGeneration
	confirmed := ps.Path == h.path && ps.Hash == src.hash && ps.IsHealthy && !ps.IsStopped
	ps.mu.RUnlock()
	if !confirmed || generation == 0 || h.ram.Generation() != generation ||
		h.released.Load() || h.wakeRefused.Load() || w.ctx.Err() != nil {
		return false
	}
	state, _ := app.playbackRegistry.Load(h.path)
	target, _ := tailFillTargets.Load(h.path)
	_, active := app.activeHandles.Load(h)
	// Range may have observed a fetch that returned during these checks.
	_, waiting := redialWaits.Load(w)
	return active && waiting && state == ps && target == tailFillTarget(src)
}
