package daemon

import "time"

type deliveredRange struct {
	openID       uint64
	off, end, at int64
}

// Record the final positive FUSE reply, after all refills and any in-place
// subtitle projection. A repair spanning sessions has no single owner.
// The staged parts are bounded by the refill limit and checked read paths.
func (d *deliveryRequest) recordBufferRange(h *MkvHandle, owner *TTFFSession, off int64, size int) {
	if d.count == 0 || size <= 0 || off < 0 || off > h.size-int64(size) || h.released.Load() {
		return
	}
	s := d.parts[0].session
	// Cold opens and idle resumes can create a session during the read.
	// An existing session, however, must still own the first part.
	if owner != nil && owner != s {
		return
	}
	if s == nil || s.closed.Load() || s.path != h.path || s.hash != h.openHash || s.size != h.size {
		return
	}
	total := 0
	for _, part := range d.parts[:d.count] {
		if part.session != s {
			return
		}
		total += part.n
	}
	if total == size {
		s.readRangeMu.Lock()
		s.lastDelivery = deliveredRange{openID: h.openID, off: off, end: off + int64(size), at: time.Now().UnixNano()}
		s.readRangeMu.Unlock()
	}
}

func (s *TTFFSession) deliveredRange() deliveredRange {
	s.readRangeMu.Lock()
	defer s.readRangeMu.Unlock()
	return s.lastDelivery
}

func (s *TTFFSession) fillDeliveredAhead(v *sessionView) {
	if reply := s.deliveredRange(); reply.at != 0 {
		s.fillAheadRange(v, reply.off, reply.end)
		// With a valid range and file index, only a missing piece map
		// leaves both measurements unset. Keep this evidence separate
		// from a measured engine frontier or a known gap.
		if v.AheadBytes == nil && v.FrontierOffset == nil && s.fileIndex > 0 &&
			reply.off >= 0 && reply.end > reply.off && reply.end < s.size && reply.openID != 0 {
			v.cachedAheadBytes = s.cachedAhead(reply)
		}
		// Before EOF, a truncated piece map cannot establish an empty buffer.
		if reply.end < s.size && v.AheadBytes != nil && *v.AheadBytes == 0 && v.gapOffset == nil {
			v.AheadBytes, v.FrontierOffset = nil, nil
		}
	}
}

// RAM coverage is keyed by path. Fence the metadata scan with the
// delivering open's resolved identity so a replacement cannot supply it.
func (s *TTFFSession) cachedAhead(reply deliveredRange) *int64 {
	var handle *MkvHandle
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.openID != reply.openID {
			return true
		}
		handle = h
		return false
	})
	if handle == nil || handle.path != s.path || handle.openHash != s.hash || handle.size != s.size ||
		handle.released.Load() || handle.wakeRefused.Load() {
		return nil
	}
	key := rollingKey(s.path, handle.ram)
	if key.Generation == 0 || key.Hash != s.hash || key.File != s.fileIndex || key.Size != s.size {
		return nil
	}
	limit := reply.end + min(s.size-reply.end, aheadScanCap)
	// Each cache is sampled separately. Adjacent ranges might never
	// coexist, so compare only runs starting at the same delivered end.
	run := sessionCacheRun(s.path, reply.end, limit)
	if cache := activeRolling.Load(); cache != nil {
		run = max(run, cache.store.CoveredRun(key, reply.end, limit))
	}
	if run <= 0 || run > limit-reply.end || s.closed.Load() || handle.released.Load() ||
		handle.wakeRefused.Load() || rollingKey(s.path, handle.ram) != key {
		return nil
	}
	return &run
}

// A session can close or be replaced while coverage is being measured.
// Check the live record separately from the sticky TTFF confirmation.
func (v *sessionView) currentBufferPlayback(plex bool) *TTFFSession {
	if !plex && !v.Confirmed {
		return nil
	}
	session, _ := sessions.Load(v.Path)
	s, _ := session.(*TTFFSession)
	if s == nil || s.id != v.ID || s.closed.Load() {
		return nil
	}
	entry, _ := app.playbackRegistry.Load(v.Path)
	ps, _ := entry.(*PlaybackState)
	if ps == nil {
		return nil
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.Hash != v.Hash || ps.IsStopped || !plex && !ps.IsHealthy {
		return nil
	}
	return s
}

// markActiveBufferReaders annotates snapshot copies only. A reopen can refresh
// TTFF's idle clock without serving a byte. Use demand from the live FUSE open
// itself, including a blocked read after the previous delivery has gone quiet.
func markActiveBufferReaders(now time.Time, views []sessionView) {
	markActiveBufferReadersWithin(now, views, 0)
}

// A bounded background census discards its result if either registry exceeds
// the scan limit. The existing Prometheus path still checks every handle.
func markActiveBufferReadersWithin(now time.Time, views []sessionView, limit int) bool {
	if gc() == nil || len(views) == 0 && limit == 0 {
		return true
	}
	plex := dashboardPlexEnabled()
	var census map[uint64]dashboardPlexOpen
	playing := make(map[dashboardPlexRow]dashboardPlexOpen)
	if plex {
		var rows map[dashboardPlexOpen]dashboardPlexPlayback
		if limit > 0 {
			census = make(map[uint64]dashboardPlexOpen)
		}
		if p := processDashboardPlex.Load(); p != nil {
			rows = p.snapshotWithin(now, limit, census)
		}
		if limit > 0 && rows == nil {
			return false
		}
		for open, observation := range rows {
			if observation.State == "playing" || observation.buffering {
				playing[open.row] = open
			}
		}
	}

	candidates := make(map[dashboardPlexRow]*sessionView)
	for i := range views {
		v := &views[i]
		v.activeReader = false
		key := dashboardPlexRow{path: v.Path, hash: v.Hash}
		if v.Hash != "" && (!plex || playing[key].ID != 0) {
			candidates[key] = v
		}
	}
	if len(candidates) == 0 && census == nil {
		return true
	}
	visited := 0
	pending := make(map[*MkvHandle]bool)
	fuseReadsInFlight.Range(func(_, value any) bool {
		visited++
		if limit > 0 && visited > limit {
			return false
		}
		if h, ok := value.(*MkvHandle); ok {
			pending[h] = true
		}
		return true
	})
	if limit > 0 && visited > limit {
		return false
	}
	visited = 0
	window := primaryActiveWindow()
	consistent := true
	app.activeHandles.Range(func(k, _ any) bool {
		visited++
		if limit > 0 && visited > limit {
			return false
		}
		h := k.(*MkvHandle)
		if h.released.Load() {
			return true
		}
		key := dashboardPlexRow{path: h.path, hash: h.openHash}
		if census != nil {
			// A second registry walk must see the same generations, even
			// for unmatched opens that never become candidate readers.
			open, ok := census[h.openID]
			if !ok || open.row != key || open.OpenedAt != h.openedAt.UnixNano() {
				consistent = false
				return false
			}
			delete(census, h.openID)
		}
		v := candidates[key]
		if v == nil {
			return true
		}
		if open := playing[key]; plex && (open.ID != h.openID || open.OpenedAt != h.openedAt.UnixNano()) {
			return true
		}
		s := v.currentBufferPlayback(plex)
		if s == nil {
			return true
		}
		reply := s.deliveredRange()
		if reply.at == 0 || reply.openID != h.openID || reply.end >= v.Size {
			return true
		}
		age := now.Sub(time.Unix(0, reply.at))
		if !pending[h] && (age < 0 || age > window) {
			return true
		}
		// Usually the last inner read ended at the successful reply's end.
		// Recompute only if a discarded read changed that position.
		if v.LastReadEnd == nil || *v.LastReadEnd != reply.end {
			v.AheadBytes, v.FrontierOffset, v.gapOffset = nil, nil, nil
			s.fillAheadRange(v, reply.off, reply.end)
		}
		v.activeReader = v.AheadBytes != nil && (*v.AheadBytes > 0 || v.gapOffset != nil)
		return true
	})
	return limit == 0 || visited <= limit && consistent && len(census) == 0
}
