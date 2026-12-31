package daemon

import (
	"flodni/internal/gostorm/native"
	"flodni/internal/promtext"
	"math"
	"sort"
	"sync/atomic"
	"time"
)

// Bytes ready ahead of the player, per open session. Computed when /api/sessions or the
// metrics are asked for, never on the read path.
const (
	// aheadScanCap bounds how far past the last read offset the scan looks, so ahead_bytes
	// never exceeds it and the piece snapshot stays small.
	aheadScanCap = int64(1 << 30)
	// aheadWarmupGrace is how long after open a session is left out of
	// flodni_sessions_min_ahead_bytes: a cold start has nothing buffered and would make the
	// minimum flap on every play.
	aheadWarmupGrace = 60 * time.Second
)

// aheadBoundsBytes are the flodni_session_ahead_bytes buckets: 1, 4, 16, 32, 64, 128, 256,
// 512, 768 and 1024 MiB.
var aheadBoundsBytes = []float64{1 << 20, 4 << 20, 16 << 20, 32 << 20, 64 << 20, 128 << 20, 256 << 20, 512 << 20, 768 << 20, 1024 << 20}

// sessionView is one entry of the open list: the record plus fields computed per request.
// The record's fields keep their names and order; the new ones follow.
type sessionView struct {
	sessionRecord
	SessionAgeSeconds *int64 `json:"session_age_seconds,omitempty"`
	LastReadOffset    *int64 `json:"last_read_offset,omitempty"`
	LastReadEnd       *int64 `json:"last_read_end,omitempty"`
	AheadBytes        *int64 `json:"ahead_bytes,omitempty"`
	FrontierOffset    *int64 `json:"frontier_offset,omitempty"`
	// gapOffset is the first byte known to be missing from all sources.
	gapOffset        *int64
	activeReader     bool   // Current buffer warnings only. Confirmed is historical.
	cachedAheadBytes *int64 // Dashboard-only lower bound when the piece map is absent.
	// stuckFor is how long the oldest read in flight has run; for the starved re-announce only.
	stuckFor time.Duration
	// The pump of the session's file, absent while none runs. They say why ahead_bytes is
	// shallow: where the pump fetches against where the player is, whether a primary
	// handle is open (the pump follows it) and how many handles share the pump.
	PumpOffset        *int64 `json:"pump_offset,omitempty"`
	PlayerOff         *int64 `json:"player_off,omitempty"`
	Primary           *bool  `json:"primary,omitempty"`
	Refs              *int32 `json:"refs,omitempty"`
	RollingBytes      *int64 `json:"rolling_bytes,omitempty"`
	RollingAheadBytes *int64 `json:"rolling_ahead_bytes,omitempty"`
}

// fillPump adds the pump fields of the session's file. Read-only: atomics and the two
// sync.Map reads, no lock of the pump or of a handle.
func (s *TTFFSession) fillPump(v *sessionView) {
	val, ok := app.activePumps.Load(s.path)
	if !ok {
		return
	}
	ps, ok := val.(*NativePumpState)
	if !ok {
		return
	}
	pumpOff, playerOff, refs := ps.pumpOff.Load(), atomic.LoadInt64(&ps.playerOff), atomic.LoadInt32(&ps.refCount)
	primary := false
	app.activeHandles.Range(func(key, _ any) bool {
		if h := key.(*MkvHandle); h.path == s.path && h.isPrimaryHandle.Load() {
			primary = true
			return false
		}
		return true
	})
	v.PumpOffset, v.PlayerOff, v.Primary, v.Refs = &pumpOff, &playerOff, &primary, &refs
}

var (
	sessionFilePieces = native.FilePieces
	sessionCacheRun   = func(path string, off, limit int64) int64 { return raCache.CoveredRun(path, off, limit) }
)

// engineEnd returns the end (exclusive, file offset, at most limit) of the run of verified
// complete pieces that starts at pos, or pos itself when the piece under pos is not complete.
// The second result distinguishes an incomplete piece from the end of the bitmap.
func engineEnd(pm *native.FilePieceMap, pos, limit int64) (int64, bool) {
	for pos < limit {
		if pm.FileOffset < 0 || pm.FileOffset > math.MaxInt64-pos {
			return pos, false
		}
		absolute := pm.FileOffset + pos
		k := absolute/pm.PieceLen - int64(pm.First)
		if k < 0 || k >= int64(len(pm.Complete)) {
			return pos, false
		}
		if !pm.Complete[k] {
			return pos, true
		}
		pos += min(limit-pos, pm.PieceLen-absolute%pm.PieceLen)
	}
	return pos, false
}

// computeAhead measures from file offset from up to limit (exclusive; the caller clamps it
// to the file size and the scan cap).
//
// frontier is the end of the run of verified complete pieces that starts at from, the
// engine alone: from itself when the piece under it is not complete.
// ahead is how many bytes from from on can be read without waiting: it walks forward over
// RAM, rolling SSD and complete engine pieces and stops at the first
// byte none has, or at limit. So ahead >= frontier-from.
// gap stays nil at the scan limit, on guard exhaustion or when coverage is unknown.
func computeAhead(from, limit int64, pm *native.FilePieceMap, cacheRun func(off, limit int64) int64) (ahead, frontier int64, gap *int64) {
	if pm == nil || pm.PieceLen <= 0 || from >= limit {
		return 0, from, nil
	}
	frontier, _ = engineEnd(pm, from, limit)
	pos := from
	// Each pass moves pos forward or ends the loop; the bound is only a guard against a
	// cache and an engine that keep trading one byte.
	for i := 0; i < 4096 && pos < limit; i++ {
		next := pos
		if run := cacheRun(next, limit); run > 0 {
			next += run
		}
		next, incomplete := engineEnd(pm, next, limit)
		if next == pos {
			if incomplete {
				return pos - from, frontier, new(pos)
			}
			break
		}
		pos = next
	}
	return pos - from, frontier, nil
}

// fillAhead adds the fields that need the engine. It leaves them unset for a session that
// has read nothing yet, whose stub carries no file index, or whose torrent the engine does
// not hold.
func (s *TTFFSession) fillAhead(v *sessionView) {
	// Concurrent handles can seek in opposite directions. Snapshot one
	// complete read before consulting either the engine or the RAM cache.
	s.readRangeMu.Lock()
	off, end := s.lastOff.Load(), s.lastEnd.Load()
	s.readRangeMu.Unlock()
	s.fillAheadRange(v, off, end)
}

func (s *TTFFSession) fillAheadRange(v *sessionView, off, end int64) {
	if off < 0 {
		return
	}
	end = max(end, off)
	v.LastReadOffset, v.LastReadEnd = &off, &end
	if s.fileIndex <= 0 || s.size <= 0 {
		return
	}
	if end >= s.size {
		ahead, frontier := int64(0), s.size
		v.AheadBytes, v.FrontierOffset = &ahead, &frontier
		return
	}
	limit := end + min(s.size-end, aheadScanCap)
	cache, key := s.rollingCoverage(v, end, limit)
	pm := sessionFilePieces(s.hash, s.fileIndex, end, limit)
	if pm == nil {
		return
	}
	ahead, frontier, gap := computeAhead(end, limit, pm, func(o, l int64) int64 { return cache.cachedRun(key, o, l, sessionCacheRun) })
	v.AheadBytes, v.FrontierOffset, v.gapOffset = &ahead, &frontier, gap
}

// openSessionViews lists the open sessions, oldest first, with the per-request fields.
func openSessionViews(now time.Time) []sessionView { return openSessionViewsWhere(now, nil) }

// openSessionViewsWhere is openSessionViews for the sessions keep accepts (nil: all), chosen
// before the engine-touching ahead is computed.
func openSessionViewsWhere(now time.Time, keep func(*TTFFSession) bool) []sessionView {
	return sessionViews(now, keep, (*TTFFSession).fillAhead)
}

func sessionViews(now time.Time, keep func(*TTFFSession) bool, fill func(*TTFFSession, *sessionView)) []sessionView {
	out := []sessionView{}
	sessions.Range(func(_, val any) bool {
		s := val.(*TTFFSession)
		if keep != nil && !keep(s) {
			return true
		}
		v := sessionView{sessionRecord: s.record(time.Time{}, false)}
		age := max(int64(now.Sub(time.Unix(0, s.openedAt.Load())).Seconds()), 0)
		v.SessionAgeSeconds = &age
		v.stuckFor = s.stuckFor(now)
		// The sources are sampled separately. Take the cursor first so a pump
		// advancing during the coverage scan cannot turn its frontier into a gap.
		s.fillPump(&v)
		fill(s, &v)
		out = append(out, v)
		return true
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].OpenedAt != out[j].OpenedAt {
			return out[i].OpenedAt < out[j].OpenedAt
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// minAheadBytes takes the smallest measured buffer among active readers past
// the grace period. No eligible reader leaves the gauge without a sample.
func minAheadBytes(vs []sessionView) (int64, bool) {
	var best int64
	found := false
	for _, v := range vs {
		if !v.activeReader || v.AheadBytes == nil || v.SessionAgeSeconds == nil ||
			*v.SessionAgeSeconds < int64(aheadWarmupGrace/time.Second) {
			continue
		}
		if !found || *v.AheadBytes < best {
			best, found = *v.AheadBytes, true
		}
	}
	return best, found
}

// aheadHistogram keeps the original TTFF measurements, even for inactive sessions.
func aheadHistogram(vs []sessionView) promtext.Histogram {
	h := promtext.Histogram{Bounds: aheadBoundsBytes, Counts: make([]int64, len(aheadBoundsBytes)+1)}
	for _, v := range vs {
		if v.AheadBytes == nil {
			continue
		}
		i := sort.SearchFloat64s(aheadBoundsBytes, float64(*v.AheadBytes))
		h.Counts[i]++
		h.Sum += float64(*v.AheadBytes)
	}
	return h
}

func pumpGapCount(vs []sessionView) int64 {
	gaps, _ := pumpGapSummary(vs)
	return gaps
}

func pumpGapSummary(vs []sessionView) (gaps int64, shortest *int64) {
	for _, v := range vs {
		if v.activeReader && v.gapOffset != nil && v.PumpOffset != nil && *v.gapOffset < *v.PumpOffset {
			gaps++
			// A proven gap ends the measured run from the last read end.
			if v.AheadBytes != nil && (shortest == nil || *v.AheadBytes < *shortest) {
				shortest = v.AheadBytes
			}
		}
	}
	return gaps, shortest
}

// collectSessionAheadProm writes the ahead families from one snapshot at scrape.
func collectSessionAheadProm(w *promtext.Writer) {
	views := openSessionViews(time.Now())
	histogram := aheadHistogram(views)
	markActiveBufferReaders(time.Now(), views)
	var minSample []promtext.Sample
	if v, ok := minAheadBytes(views); ok {
		minSample = append(minSample, promSample(v))
	}
	w.Gauge("flodni_sessions_min_ahead_bytes",
		"Smallest measured ahead_bytes over active torrent readers at least 60 seconds old. No sample while none qualify.",
		minSample...)
	gaps, distance := pumpGapSummary(views)
	w.Gauge("flodni_sessions_with_pump_gap",
		"Active torrent readers with a byte missing from RAM, rolling SSD and verified engine pieces before the pump cursor, within 1 GiB of the last read end.",
		promSample(gaps))
	var minDistance []promtext.Sample
	if distance != nil {
		minDistance = append(minDistance, promSample(*distance))
	}
	w.Gauge("flodni_sessions_min_pump_gap_distance_bytes",
		"Shortest distance from the last read end to a known gap before the pump cursor among active torrent readers. No sample without a known gap.",
		minDistance...)
	w.Histogram("flodni_session_ahead_bytes",
		"ahead_bytes of each open session at scrape: bytes the player can read from its last read offset without waiting, capped at 1 GiB.",
		histogram)
}
