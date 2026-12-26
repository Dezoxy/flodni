package daemon

import "time"

// A session can close or be replaced while coverage is being measured.
// Check the live record separately from the sticky TTFF confirmation.
func (v *sessionView) currentBufferPlayback(plex bool) bool {
	if !plex && !v.Confirmed {
		return false
	}
	session, _ := sessions.Load(v.Path)
	s, _ := session.(*TTFFSession)
	if s == nil || s.id != v.ID || s.closed.Load() {
		return false
	}
	entry, _ := app.playbackRegistry.Load(v.Path)
	ps, _ := entry.(*PlaybackState)
	if ps == nil {
		return false
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.Hash == v.Hash && !ps.IsStopped && (plex || ps.IsHealthy)
}

// markActiveBufferReaders annotates snapshot copies only. A reopen can refresh
// TTFF's idle clock without serving a byte. Use demand from the live FUSE open
// itself, including a blocked read after the previous delivery has gone quiet.
func markActiveBufferReaders(now time.Time, views []sessionView) {
	if len(views) == 0 || gc() == nil {
		return
	}
	plex := dashboardPlexEnabled()
	playing := make(map[dashboardPlexRow]dashboardPlexOpen)
	if plex {
		if p := processDashboardPlex.Load(); p != nil {
			for open, observation := range p.snapshotAt(now) {
				if observation.State == "playing" || observation.buffering {
					playing[open.row] = open
				}
			}
		}
	}

	candidates := make(map[dashboardPlexRow]*sessionView)
	for i := range views {
		v := &views[i]
		v.activeReader = false
		key := dashboardPlexRow{path: v.Path, hash: v.Hash}
		if v.Hash == "" || v.LastReadEnd == nil || *v.LastReadEnd >= v.Size ||
			v.AheadBytes == nil || *v.AheadBytes == 0 && v.gapOffset == nil {
			continue
		}
		if plex && playing[key].ID == 0 {
			continue
		}
		if v.currentBufferPlayback(plex) {
			candidates[key] = v
		}
	}
	if len(candidates) == 0 {
		return
	}
	pending := make(map[*MkvHandle]bool)
	fuseReadsInFlight.Range(func(_, value any) bool {
		if h, ok := value.(*MkvHandle); ok {
			pending[h] = true
		}
		return true
	})
	window := primaryActiveWindow()
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		key := dashboardPlexRow{path: h.path, hash: h.openHash}
		v := candidates[key]
		if v == nil || h.released.Load() {
			return true
		}
		if open := playing[key]; plex && (open.ID != h.openID || open.OpenedAt != h.openedAt.UnixNano()) {
			return true
		}
		last := h.lastDelivery.Load()
		age := now.Sub(time.Unix(0, last))
		if pending[h] || last > 0 && age >= 0 && age <= window {
			v.activeReader = true
		}
		return true
	})
}
