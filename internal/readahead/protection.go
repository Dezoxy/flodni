package readahead

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// ProtectionStats measures contiguous unread payload. Overlapping readers
// share bytes. Positions counts distinct offsets on resident paths.
type ProtectionStats struct {
	PayloadBytes, ProtectedBytes, ProtectedEvictions, Positions int64
	ByPath                                                      map[string]int64
}

func protectionWindow(budget, positions int64) int64 {
	return min(128<<20, budget/max(1, positions))
}

// A gap ends protection. Holding an island at the expense of playable
// bytes would shrink the very run the cache is trying to preserve.
type playbackRun struct {
	off, end int64 // exclusive end
}

func (c *Cache) playerRuns(path string) []playbackRun {
	offsets := c.cfg.PlaybackOffsets(path)
	runs := make([]playbackRun, 0, len(offsets))
	for _, off := range offsets {
		if off >= 0 {
			runs = append(runs, playbackRun{off: off})
		}
	}
	slices.SortFunc(runs, func(a, b playbackRun) int { return cmp.Compare(a.off, b.off) })
	return slices.Compact(runs)
}

// PlaybackProtection samples the same positions and windows as eviction.
// No handle lock or cache access timestamp is needed for this snapshot.
func (c *Cache) PlaybackProtection() ProtectionStats {
	c.muEvict.Lock()
	defer c.muEvict.Unlock()
	stats := ProtectionStats{ProtectedEvictions: c.protectedEvictions.Load(), ByPath: make(map[string]int64)}
	budget := c.cfg.Budget()
	if budget <= 0 {
		budget = 256 << 20
	}
	c.scanPaths(time.Now().UnixNano(), budget, true)
	for path, st := range c.scratch {
		stats.PayloadBytes += st.bytes
		stats.Positions += int64(len(st.runs))
		var end, protected int64
		for _, run := range st.runs {
			n := max(0, run.end-max(end, run.off))
			protected += n
			end = max(end, run.end)
		}
		// A later write may have extended the run since scanPaths
		// counted resident bytes. Keep this sample internally consistent.
		stats.ByPath[path] = min(protected, st.bytes)
		stats.ProtectedBytes += stats.ByPath[path]
	}
	return stats
}

func (c *Cache) measureRuns(window int64) {
	for path, st := range c.scratch {
		for i, run := range st.runs {
			limit := run.off + min(window, math.MaxInt64-run.off)
			st.runs[i].end = run.off + c.CoveredRun(path, run.off, limit)
		}
	}
}

// Measure distance from the closest reader at or before this chunk.
// The first reader still needs the entire unread suffix for spill.
func (v *victim) classifyRun() {
	v.unread = max(v.st.player, v.buf.start)
	for _, run := range v.st.runs {
		if run.off > v.buf.end {
			break
		}
		v.st.player = run.off
		if run.end > run.off && run.end > v.buf.start {
			v.protected = true
		}
	}
}
