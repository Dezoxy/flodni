package daemon

import (
	"maps"
	"time"
)

// Align with the final sorted rows. No path, session or handle ID leaves
// Core. The fourth value has bits for buffering, duplicate opens and a
// longer-lived TTFF record whose stalls and coverage cannot be attributed.
type dashboardWindow struct {
	Schema    int       `json:"schema"`
	PlexAgeMS *int64    `json:"plex_age_ms"`
	Sessions  []*[4]any `json:"sessions"`
}

type windowReader struct {
	owner             any // exact pointer used by pendingReadAges
	session           *TTFFSession
	replay            *playReplay
	shared, duplicate bool
}

type readerWindow map[uint64]windowReader

// Bracket the normal session snapshot with bounded, in-memory censuses.
// TTFF can outlive a file open or be replaced while coverage is measured.
func windowReaders(visible bool) readerWindow {
	if !visible || app == nil {
		return nil
	}
	readers := readerWindow{}
	visited, live := 0, 0
	complete := true
	app.activeHandles.Range(func(k, _ any) bool {
		visited++
		if visited > 2*dashboardSessionLimit {
			return false
		}
		h := k.(*MkvHandle)
		if h.released.Load() {
			return true
		}
		live++
		if live > dashboardSessionLimit || len(h.path) > qualityPathLimit {
			complete = false
			return false
		}
		v, _ := sessions.Load(h.path)
		s, _ := v.(*TTFFSession)
		if s == nil || s.closed.Load() || s.playStopped.Load() || s.opening.Load() != 0 {
			return true
		}
		r := windowReader{owner: h, session: s, replay: s.replay.Load(), shared: s.sharedOpens.Load() || s.originOpenID != h.openID}
		if _, ok := readers[s.id]; ok {
			r.owner, r.duplicate = nil, true
		}
		readers[s.id] = r
		return true
	})
	if !complete || visited > 2*dashboardSessionLimit {
		return nil
	}
	total, handles := liveUsenetSessions(dashboardSessionLimit - live)
	if total != len(handles) {
		return nil
	}
	paths := map[string]uint64{}
	for _, u := range handles {
		// Path and ID are immutable for this open.
		path, id := u.view.Path, u.view.ID
		if len(path) > qualityPathLimit {
			return nil
		}
		other, dup := paths[path]
		if dup {
			readers[other] = windowReader{duplicate: true}
			readers[id] = windowReader{duplicate: true}
		} else {
			readers[id] = windowReader{owner: u}
			paths[path] = id
		}
	}
	return readers
}

func windowAge(elapsed time.Duration) any {
	if elapsed < 0 || elapsed > time.Minute {
		return nil
	}
	return elapsed.Milliseconds()
}

func (r windowReader) events(row dashboardSession, pending qualityPending, now time.Time) *[4]any {
	if r.duplicate && row.Plex == nil {
		return &[4]any{nil, nil, nil, 2}
	}
	flags := 0
	var seek, failed, waiting any
	ms, active := pending[r.owner]
	switch h := r.owner.(type) {
	case *MkvHandle:
		s := r.session
		if row.Source != "torrent" || h.openHash != s.hash || h.openID == 0 || h.openedAt.IsZero() || h.released.Load() {
			return nil
		}
		if r.shared || r.replay != nil || s.resumedFrom != 0 {
			flags |= 4
		}
		if r.replay != nil {
			// A pending request or player sample can predate the new play.
			start := time.Unix(0, r.replay.openedAt)
			if active && ms >= now.Sub(start).Milliseconds() || row.Plex != nil && row.Plex.observedAt.Before(start) {
				return nil
			}
		}
		if !r.shared && s.resumedFrom == 0 {
			var current playSummary
			current.merge(s)
			t := current.timeline
			if !t.uncertain {
				at, opened := playTimingAt(now), playTimingAt(h.openedAt)
				if t.seek >= opened {
					seek = windowAge(time.Duration(at - t.seek))
				}
				// Checked demand can fail without a swarm verdict. merge
				// already checked the worker evidence against terminal replies.
				if t.failures > 0 && t.last >= opened {
					failed = windowAge(time.Duration(at - t.last))
				}
			}
		}
	case *usenetSession:
		if row.Source != "usenet" {
			return nil
		}
		h.mu.Lock()
		seek = windowAge(now.Sub(h.lastSeek))
		if row.FailedReads > 0 {
			failed = windowAge(now.Sub(h.lastFailure))
		}
		h.mu.Unlock()
	default:
		return nil
	}
	if active {
		waiting = min(ms, int64(60000))
	}
	if row.Plex != nil && row.Plex.buffering {
		flags |= 1
	}
	return &[4]any{waiting, seek, failed, flags}
}

func (before readerWindow) snapshot(total int, rows []dashboardSession, now time.Time) *dashboardWindow {
	if len(before) == 0 || len(rows) != total {
		return nil
	}
	pending, complete := pendingReadAges(now)
	if !complete {
		return nil
	}
	out := &dashboardWindow{Schema: 1, Sessions: make([]*[4]any, len(rows))}
	anyRow := false
	for i, row := range rows {
		if row.Source == "unknown" {
			continue
		}
		if p := row.Plex; p != nil {
			age := now.Sub(p.observedAt)
			if age < 0 || age >= 2*dashboardPlexInterval {
				continue
			}
			out.PlexAgeMS = new(age.Milliseconds())
		}
		out.Sessions[i] = before[row.sessionID].events(row, pending, now)
		anyRow = anyRow || out.Sessions[i] != nil
	}
	if !anyRow || !maps.Equal(before, windowReaders(true)) {
		return nil
	}
	return out
}
