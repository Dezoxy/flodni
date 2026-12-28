package daemon

import (
	"cmp"
	"regexp"
	"slices"
	"sync/atomic"
	"time"
)

const (
	playHistoryDayLimit      = 40
	playHistoryIncidentLimit = 32
	playHistoryCountLimit    = 1<<32 - 1
	playHistoryTimeLimit     = 1<<53 - 1
	playHistoryMinute        = "2006-01-02T15:04Z"
)

var (
	processPlaybackHistory atomic.Pointer[playbackHistory]
	playRelease            = regexp.MustCompile(`^(dev|v[0-9]{4}\.(?:[1-9]|1[0-2])\.(?:0|[1-9][0-9]{0,9}))$`)
)

// Only a finished confirmed play supplies these values. No source path,
// hash, viewer, byte totals or arbitrary metadata enter this boundary.
type playHistoryEvent struct {
	outcome                   string
	failures, stalls, stallMS int64
	eligible                  bool
	timing                    *playFailureTiming
}

type playHistoryTally struct {
	Attempts, FailedStart, Interrupted, Served, Short, Recovered int64
	Eligible, Stalled, Failures, Stalls, StallMS                 int64
}

type playHistoryDay struct {
	Day, Release string
	playHistoryTally
}

type playHistoryIncident struct {
	Minute, Release, Outcome  string
	Failures, Stalls, StallMS int64
	Eligible                  bool
	timing                    *playFailureTiming
}

type playHistoryState struct {
	Schema    int                   `json:"schema"`
	Clipped   string                `json:"clipped"`
	Daily     []playHistoryDay      `json:"daily"`
	Incidents []playHistoryIncident `json:"incidents"`
}

// The compact tuples are constructed only here, after typed validation.
// Null stall fields distinguish an ineligible play from zero observed stalls.
type dashboardPlaybackHistory struct {
	timing    *dashboardFailureTiming
	Schema    int       `json:"schema"`
	Today     string    `json:"today"`
	Degraded  bool      `json:"degraded"`
	Truncated bool      `json:"truncated"`
	Daily     [][13]any `json:"daily"`
	Incidents [][6]any  `json:"incidents"`
}

func (h *playbackHistory) snapshot() *dashboardPlaybackHistory {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	now := h.now().UTC()
	state, degraded := h.state.clone(), h.degraded
	h.mu.Unlock()
	state.prune(now)
	out := &dashboardPlaybackHistory{
		Schema: 1, Today: now.Format(time.DateOnly), Degraded: degraded, Truncated: state.Clipped != "",
		Daily: make([][13]any, 0, len(state.Daily)), Incidents: make([][6]any, 0, len(state.Incidents)),
	}
	// A clock correction can put today's evidence in the future. Withhold
	// the entire affected day, including its matching denominators.
	if state.future(now) {
		out.Degraded = true
		state.Daily = slices.DeleteFunc(state.Daily, func(d playHistoryDay) bool { return d.Day >= out.Today })
		state.Incidents = slices.DeleteFunc(state.Incidents, func(i playHistoryIncident) bool { return i.Minute[:10] >= out.Today })
	}
	for _, d := range state.Daily {
		out.Daily = append(out.Daily, [13]any{d.Day, d.Release, d.Attempts, d.FailedStart, d.Interrupted,
			d.Served, d.Short, d.Recovered, d.Eligible, d.Stalled, d.Failures, d.Stalls, d.StallMS})
	}
	out.timing = dashboardTiming(state.Incidents)
	for _, i := range state.Incidents {
		row := [6]any{i.Minute, i.Release, i.Outcome, i.Failures}
		if i.Eligible {
			row[4], row[5] = i.Stalls, i.StallMS
		}
		out.Incidents = append(out.Incidents, row)
	}
	return out
}

func (s playHistoryState) future(now time.Time) bool {
	day := now.Format(time.DateOnly)
	return s.Clipped > day || len(s.Daily) > 0 && s.Daily[len(s.Daily)-1].Day > day ||
		len(s.Incidents) > 0 && s.Incidents[len(s.Incidents)-1].Minute > now.Format(playHistoryMinute)
}

func (s playHistoryState) clone() playHistoryState {
	s.Daily = slices.Clone(s.Daily)
	s.Incidents = slices.Clone(s.Incidents)
	return s
}

func (s *playHistoryState) prune(now time.Time) bool {
	first := now.AddDate(0, 0, -29).Format(time.DateOnly)
	before, clipped := len(s.Daily), s.Clipped
	s.Daily = slices.DeleteFunc(s.Daily, func(d playHistoryDay) bool { return d.Day < first })
	s.Incidents = slices.DeleteFunc(s.Incidents, func(i playHistoryIncident) bool { return i.Minute[:10] < first })
	if s.Clipped < first {
		s.Clipped = ""
	}
	return before != len(s.Daily) || clipped != s.Clipped
}

func comparePlayDays(a, b playHistoryDay) int {
	return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.Release, b.Release))
}

func (e playHistoryEvent) valid() bool {
	if e.failures < 0 || e.failures > playHistoryCountLimit || e.stalls < 0 || e.stalls > playHistoryCountLimit ||
		e.stallMS < 0 || e.stallMS > playHistoryTimeLimit || !e.eligible && e.stalls != 0 || e.stalls == 0 && e.stallMS != 0 {
		return false
	}
	switch e.outcome {
	case "failed_start", "interrupted":
		return e.failures > 0
	case "served":
		return true
	case "short":
		return e.failures == 0
	}
	return false
}

func (d *playHistoryTally) add(e playHistoryEvent) {
	d.Attempts++
	switch e.outcome {
	case "failed_start":
		d.FailedStart++
	case "interrupted":
		d.Interrupted++
	case "served":
		d.Served++
		if e.failures > 0 {
			d.Recovered++
		}
	case "short":
		d.Short++
	}
	if e.eligible {
		d.Eligible++
	}
	if e.stalls > 0 {
		d.Stalled++
	}
	d.Failures += e.failures
	d.Stalls += e.stalls
	d.StallMS += e.stallMS
}

func (s *playHistoryState) add(now time.Time, release string, e playHistoryEvent) {
	s.prune(now)
	d := playHistoryDay{Day: now.Format(time.DateOnly), Release: release}
	pos, found := slices.BinarySearchFunc(s.Daily, d, comparePlayDays)
	if found {
		d = s.Daily[pos]
	}
	d.add(e)
	// Refuse a whole event at saturation. Clamping individual counters
	// independently would misrepresent the denominators.
	if !e.valid() || !d.valid() {
		s.Clipped = max(s.Clipped, d.Day)
		return
	}
	if found {
		s.Daily[pos] = d
	} else {
		if len(s.Daily) == playHistoryDayLimit {
			old := s.Daily[0]
			s.Clipped = max(s.Clipped, old.Day)
			s.Daily = slices.Delete(s.Daily, 0, 1)
			s.Incidents = slices.DeleteFunc(s.Incidents, func(i playHistoryIncident) bool {
				return i.Minute[:10] == old.Day && i.Release == old.Release
			})
			pos = max(0, pos-1)
		}
		s.Daily = slices.Insert(s.Daily, pos, d)
	}
	if e.failures == 0 && e.stalls == 0 {
		return
	}
	if len(s.Incidents) == playHistoryIncidentLimit {
		s.Clipped = max(s.Clipped, s.Incidents[0].Minute[:10])
		s.Incidents = slices.Delete(s.Incidents, 0, 1)
	}
	i := playHistoryIncident{now.Format(playHistoryMinute), release, e.outcome, e.failures, e.stalls, e.stallMS, e.eligible, e.timing}
	if !i.validTiming() {
		i.timing = nil
	}
	s.Incidents = append(s.Incidents, i)
}
