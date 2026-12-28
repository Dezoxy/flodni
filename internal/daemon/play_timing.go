package daemon

import "time"

const (
	ttffProbeMinRead = int64(1 << 20)  // 1MB: Plex probes never read this much
	ttffTailMinRead  = int64(64 << 10) // 64KB: scanners read at most one Cues probe chunk
	// Cap the seek attribution window so a slow swarm isn't hidden for the session.
	seekStallWindow = 15 * time.Second
)

// Keep one positive time base across resumed intervals. Sub uses Go's
// monotonic clock when available, falling back to wall time for clocks
// without a monotonic reading. Only differences leave the process.
var playTimingEpoch = time.Now()

func playTimingAt(now time.Time) int64 {
	return playTimingEpoch.UnixNano() + int64(now.Sub(playTimingEpoch))
}

func playProgress(body, deep int64) bool {
	return body >= ttffProbeMinRead || deep > ttffTailMinRead
}

// Only the relative values may leave the process. A nil recovery can
// coexist with a served outcome if progress was mostly before the failure.
type playFailureTiming struct {
	FirstMS, LastMS int64
	Phase           string
	RecoveryMS      *int64
}

// A constant-size summary per interval. No read log or timers. Order is
// the terminal reply sequence, timestamps are from the session clock.
type playTimeline struct {
	startOrder, endOrder                                 uint64
	startAt, endAt                                       int64
	first, last, seek, recovered                         int64
	failures, body, deep                                 int64
	afterSeek, priorProgress, uncertain, recoveryUnknown bool
}

func (s *playTimeline) observe(order uint64, at int64) {
	if order == 0 || order < s.endOrder || at <= 0 || at < s.endAt {
		s.uncertain = true
	}
	if s.startOrder == 0 {
		s.startOrder, s.startAt = order, at
	}
	s.endOrder, s.endAt = order, at
}

func (s *playTimeline) failure(order uint64, at int64) {
	s.observe(order, at)
	if s.failures == 0 {
		s.first = at
		s.priorProgress = s.recovered != 0
		s.afterSeek = s.seek > 0 && at-s.seek <= int64(seekStallWindow)
	}
	s.failures++
	s.last, s.body, s.deep, s.recovered = at, 0, 0, 0
	s.recoveryUnknown = false
}

func (s *playTimeline) delivery(order uint64, at, n int64, deep, jumped bool) {
	s.observe(order, at)
	if jumped {
		s.seek = at
	}
	if s.recovered == 0 {
		s.body += n
		if deep {
			s.deep += n
		}
		if playProgress(s.body, s.deep) {
			s.recovered = at
		}
	}
}

// A play can span multiple closed sessions. Don't interpolate a threshold
// crossing from two partial intervals or guess order across interleaved ones.
func (s *playTimeline) merge(next playTimeline) {
	if next.uncertain {
		s.uncertain = true
	}
	if next.startOrder == 0 || s.uncertain {
		return
	}
	if s.startOrder == 0 {
		*s = next
		return
	}
	if next.startOrder < s.startOrder {
		*s, next = next, *s
	}
	if next.startOrder <= s.endOrder || next.startAt < s.endAt {
		s.uncertain = true
		return
	}
	s.endOrder, s.endAt = next.endOrder, next.endAt
	if next.failures > 0 {
		if s.failures == 0 {
			s.first, s.afterSeek = next.first, next.afterSeek
			s.priorProgress = next.priorProgress || s.recovered != 0
		}
		s.failures += next.failures
		s.last, s.recoveryUnknown = next.last, next.recoveryUnknown
	} else if s.recovered > 0 {
		return
	} else if s.body > 0 {
		s.recoveryUnknown = true
	}
	s.body, s.deep, s.recovered = next.body, next.deep, next.recovered
}

func (s playTimeline) relative(opened int64, served bool) *playFailureTiming {
	if s.uncertain || s.failures == 0 || opened <= 0 || opened > s.startAt {
		return nil
	}
	out := &playFailureTiming{
		FirstMS: time.Duration(s.first - opened).Milliseconds(),
		LastMS:  time.Duration(s.last - opened).Milliseconds(),
		Phase:   "playback",
	}
	if s.afterSeek {
		out.Phase = "after_seek"
	} else if s.first-opened <= int64(seekStallWindow) {
		out.Phase = "early"
	} else if !s.priorProgress {
		out.Phase = "unknown"
	}
	if served && s.recovered >= s.last && !s.recoveryUnknown {
		ms := time.Duration(s.recovered - s.last).Milliseconds()
		out.RecoveryMS = &ms
	}
	return out
}
