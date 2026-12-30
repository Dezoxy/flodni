package daemon

import (
	"context"
	"time"

	"flodni/internal/readahead"
	"flodni/internal/rolling"
)

// Alternate sources at each boundary, counting an overlap only once.
// Both lookups use in-memory metadata and exclusive upper bounds.
func (c *rollingCache) cachedRun(key rolling.Key, off, limit int64, ram func(string, int64, int64) int64) int64 {
	pos := off
	for pos < limit {
		pos += ram(key.Path, pos, limit)
		if pos >= limit || c == nil || key.Generation == 0 {
			break
		}
		n := c.store.CoveredRun(key, pos, limit)
		if n == 0 {
			break
		}
		pos += n
	}
	return pos - off
}

func (h *MkvHandle) cachedRun(off, limit int64) int64 {
	if c := activeRolling.Load(); c != nil {
		return c.cachedRun(rollingKey(h.path, h.ram), off, limit, raCache.CoveredRun)
	}
	return raCache.CoveredRun(h.path, off, limit)
}

// A shared pump can outlive its creating handle. Use the retained source.
func rollingCovered(path string, source *readahead.Source, off, limit int64) bool {
	c := activeRolling.Load()
	if c == nil {
		return false
	}
	key := rollingKey(path, source)
	return key.Generation != 0 && c.cachedRun(key, off, limit, raCache.CoveredRun) == limit-off
}

func (s *TTFFSession) rollingCoverage(v *sessionView, end, limit int64) (*rollingCache, rolling.Key) {
	c := activeRolling.Load()
	key := rolling.Key{Path: s.path}
	v.RollingBytes, v.RollingAheadBytes = nil, nil
	if c != nil {
		c.mu.Lock()
		file, ok := c.files[s.path]
		c.mu.Unlock()
		if ok && file.Hash == s.hash && file.File == s.fileIndex && file.Size == s.size && liveRollingKey(s.path, file.Generation) == file {
			key = file
			v.RollingBytes = new(c.store.Bytes(key))
			v.RollingAheadBytes = new(c.store.CoveredRun(key, end, limit))
		}
	}
	return c, key
}

// Read the entire request from RAM first. Across an eviction boundary,
// require a complete reply before staging either part. A failed disk copy
// can modify dst, so the demand path always restarts at the original offset.
func (h *MkvHandle) readCached(ctx context.Context, dst []byte, off int64, started time.Time, probe bool) int {
	end := off + int64(len(dst))
	if n := raCache.CopySourceTo(h.path, off, end-1, dst, h.ram); n > 0 {
		stageRead(ctx, h.path, srcRACacheHit, time.Since(started), n, off, stallRoleOf(h, probe))
		return n
	}
	c := activeRolling.Load()
	if c == nil || off < 0 || off >= h.size || len(dst) == 0 || h.released.Load() {
		return 0
	}
	key := rollingKey(h.path, h.ram)
	if key.Generation == 0 || key.Size != h.size {
		return 0
	}
	end = min(end, h.size)
	dst = dst[:end-off]
	// Only the fully assembled range can receive delivery credit. A
	// concurrent eviction during a cross-tier copy invalidates the hit.
	ram := 0
	for pos := off; pos < end; {
		if n := raCache.CoveredRun(h.path, pos, end); n > 0 {
			got := raCache.CopySourceTo(h.path, pos, pos+n-1, dst[pos-off:pos-off+n], h.ram)
			if int64(got) != n {
				return 0
			}
			ram += got
			pos += n
			continue
		}
		n := c.store.CoveredRun(key, pos, end)
		if n == 0 {
			// Let ReadAt count the miss, or serve a just-published range.
			n = end - pos
		}
		if !c.store.ReadAt(key, pos, dst[pos-off:pos-off+n]) {
			return 0
		}
		pos += n
	}
	if h.released.Load() || h.ram.Stale() {
		return 0
	}
	role := stallRoleOf(h, probe)
	if ram == len(dst) {
		stageRead(ctx, h.path, srcRACacheHit, time.Since(started), ram, off, role)
	} else {
		part := ttffReadSplit(ctx, h.path, srcRollingHit, time.Since(started), len(dst), off, role, nil, ram)
		part.stage(ctx)
		deliveryPart{session: part.session, src: srcRACacheHit, n: ram}.stage(ctx)
	}
	return len(dst)
}
