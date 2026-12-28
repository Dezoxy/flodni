package daemon

import (
	"container/list"
	"sort"
	"sync"
	"syscall"
	"time"
)

// One entry per live FUSE handle. The list preserves open order without
// walking all entries to return a bounded sample or count duplicates.
var usenetSessions struct {
	sync.Mutex
	open list.List
}

// Private matching and measurement data. Path is relative to the virtual
// mount. Identical paths on separate handles retain distinct identities.
type usenetSessionView struct {
	ID                                    uint64 `json:"-"`
	OpenedAt                              int64  `json:"-"` // Unix nanoseconds
	Path                                  string `json:"-"`
	Size, BytesServed, Reads, FailedReads int64
	Stalls, StallsAfterSeek, MaxStallMS   int64
	FirstByteMS, LastReadOffset           *int64
	activity                              *dashboardActivity
	recentStalls                          []dashboardStall
}

type usenetSession struct {
	entry                 *list.Element
	mu                    sync.Mutex
	opened                time.Time
	view                  usenetSessionView
	lastOffset            int64
	lastSeek, lastFailure time.Time
	activity              dashboardActivityHistory
}

func openUsenetSession(path string, size int64) *usenetSession {
	usenetSessions.Lock()
	defer usenetSessions.Unlock()
	now := time.Now()
	s := &usenetSession{opened: now, view: usenetSessionView{
		ID: sessionSeq.Add(1), OpenedAt: now.UnixNano(), Path: path, Size: size,
	}}
	s.entry = usenetSessions.open.PushBack(s)
	return s
}

func (s *usenetSession) release() {
	if s == nil {
		return
	}
	usenetSessions.Lock()
	usenetSessions.open.Remove(s.entry)
	usenetSessions.Unlock()
}

// Record only completed demand reads. A caller interruption, an empty
// result or a provider prefetch says nothing about delivery or failures.
func (s *usenetSession) record(start time.Time, off, end int64, seek bool, errno syscall.Errno) {
	if s == nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &s.view
	if errno == syscall.EIO || errno == syscall.ETIMEDOUT {
		v.FailedReads++
		// Concurrent callbacks can acquire the lock in reverse order.
		if now.After(s.lastFailure) {
			s.lastFailure = now
		}
	}
	if errno != 0 || end <= off {
		return
	}
	if v.Reads == 0 {
		ms := now.Sub(s.opened).Milliseconds()
		v.FirstByteMS = &ms
	}
	if seek && now.After(s.lastSeek) {
		s.lastSeek = now
	}
	s.lastOffset = off
	v.Reads++
	v.BytesServed += end - off
	if d := now.Sub(start); d > ttffStallDuration {
		v.Stalls++
		if seek {
			v.StallsAfterSeek++
			usenetQuality.seek.Add(1)
		} else {
			usenetQuality.other.Add(1)
		}
		v.MaxStallMS = max(v.MaxStallMS, d.Milliseconds())
		s.activity.recordStall(now.UnixNano(), d.Milliseconds(), seek)
	}
}

// Copy references in open order. Never wait for a handle or its history
// while holding the registry lock. A released handle cannot be reused.
func liveUsenetSessions(limit int) (total int, handles []*usenetSession) {
	usenetSessions.Lock()
	defer usenetSessions.Unlock()
	total = usenetSessions.open.Len()
	if limit <= 0 || total == 0 {
		return total, nil
	}
	handles = make([]*usenetSession, 0, min(limit, total))
	for e := usenetSessions.open.Front(); e != nil && len(handles) < limit; e = e.Next() {
		handles = append(handles, e.Value.(*usenetSession))
	}
	return total, handles
}

// A total larger than the sample signals an incomplete set of candidates.
// Never infer a unique match from that set.
func openUsenetSessions(limit int) (total int, views []usenetSessionView) {
	total, handles := liveUsenetSessions(limit)
	if len(handles) == 0 {
		return total, nil
	}
	views = make([]usenetSessionView, 0, len(handles))
	for _, s := range handles {
		s.mu.Lock()
		view := s.view
		view.activity, view.recentStalls = s.activity.snapshot(time.Now(), nil)
		if view.Reads > 0 {
			first, off := *view.FirstByteMS, s.lastOffset
			view.FirstByteMS, view.LastReadOffset = &first, &off
		}
		s.mu.Unlock()
		views = append(views, view)
	}
	return total, views
}

// Keep the existing torrent selection and fill any remaining slots. A
// catalog filename is untrusted display text even if it looks like a stub.
func dashboardUsenetPlayback(visible bool, rows []dashboardSession, plex dashboardPlexMatches) (int, []dashboardSession) {
	limit := 0
	if visible {
		limit = dashboardSessionLimit - len(rows)
	}
	total, views := openUsenetSessions(limit)
	if len(views) == 0 {
		return total, rows
	}
	now := time.Now()
	for _, v := range views {
		rows = append(rows, dashboardSession{
			sessionID: v.ID,
			Title:     "Hidden title", Source: "usenet",
			SizeBytes: v.Size, BytesServed: v.BytesServed, FirstByteMS: v.FirstByteMS,
			Reads: v.Reads, FailedReads: v.FailedReads, Stalls: v.Stalls,
			StallsAfterSeek: v.StallsAfterSeek, MaxStallMS: v.MaxStallMS,
			Activity: v.activity, RecentStalls: v.recentStalls,
			LastReadOffset:    v.LastReadOffset,
			SessionAgeSeconds: max(int64(now.Sub(time.Unix(0, v.OpenedAt))/time.Second), 0),
		})
		plex.apply(dashboardPlexRow{usenetID: v.ID}, &rows[len(rows)-1])
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].SessionAgeSeconds > rows[j].SessionAgeSeconds })
	return total, rows
}
