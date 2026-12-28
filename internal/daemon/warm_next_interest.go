package daemon

import "time"

// One current generation per playback state, under nextEpisodeWarm.mu.
// The stop may finish before a slower play even reaches the planner.
type nextSource struct {
	last    time.Time
	current *nextInterest
}

type nextInterest struct {
	show            string
	shared, stopped bool
}

func (s *nextSource) confirm(at time.Time, started, play bool) *nextInterest {
	if !at.After(s.last) {
		if s.current != nil && play {
			s.current.shared = true
		}
		return &nextInterest{stopped: true}
	}
	s.last = at
	// A delayed stop can clear playback health without retiring a newer
	// warming interest. Its next resume is a start for playback only.
	if started && s.current == nil {
		s.current = &nextInterest{}
	} else if play && s.current != nil {
		// A second play on the same live file may belong to another
		// viewer. Neither a resume nor a stop tells us which one.
		s.current.shared = true
	}
	return s.current
}

func (s *nextSource) stop(at time.Time, multiple bool) *nextInterest {
	if !at.After(s.last) {
		return nil
	}
	s.last = at
	h := s.current
	s.current = nil
	// Retire the attribution even on ambiguity. A duplicate stop with
	// fewer handles cannot recover ownership of this generation.
	if h == nil || h.shared || multiple {
		return nil
	}
	h.stopped = true
	return h
}

// One show can have several sources for the same destination. At the
// bound, or without an attributable source, keep the work unconditionally.
const maxNextInterests = 8

type nextHolds struct {
	owners map[*nextInterest]bool
	keep   bool
}

func (h *nextHolds) add(owner *nextInterest) {
	if h.keep || h.owners[owner] {
		return
	}
	if owner == nil || len(h.owners) == maxNextInterests {
		h.keep = true
		return
	}
	if h.owners == nil {
		h.owners = make(map[*nextInterest]bool)
	}
	h.owners[owner] = true
}

func (h *nextHolds) drop(owner *nextInterest) bool {
	if !h.owners[owner] {
		return false
	}
	delete(h.owners, owner)
	return !h.keep && len(h.owners) == 0
}
