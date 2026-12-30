package daemon

import (
	"math"
	"sync"
	"time"
)

const (
	dashboardActivityTick   = 2 * time.Second
	dashboardActivityWindow = 30 * time.Second
	dashboardActivityFresh  = 6 * time.Second
)

type dashboardActivity struct {
	AgeMS         int64  `json:"age_ms"`
	IntervalMS    int64  `json:"interval_ms"`
	DeliveryBps   int64  `json:"delivery_bps"`
	AverageBps    int64  `json:"average_bps"`
	BufferSeconds *int64 `json:"buffer_seconds"`
	RAMBytes      *int64 `json:"ram_bytes"`
	DiskBytes     *int64 `json:"disk_bytes"`
	FetchBytes    *int64 `json:"fetch_bytes"`
}

type dashboardStall struct {
	AgeMS      int64 `json:"age_ms"`
	DurationMS int64 `json:"duration_ms"`
	AfterSeek  bool  `json:"after_seek"`
}

type dashboardActivityPoint struct {
	at    time.Time
	total int64
}

type dashboardStallEvent struct {
	at         int64
	durationMS int64
	afterSeek  bool
}

// The owning session bounds the lifetime. Only the background sampler,
// summary and completed stalls need the lock. No I/O while holding it.
type dashboardActivityHistory struct {
	mu      sync.Mutex
	points  [1 + dashboardActivityWindow/dashboardActivityTick]dashboardActivityPoint
	count   int
	sources deliveryStats
	known   bool
	stalls  [8]dashboardStallEvent
}

func (h *dashboardActivityHistory) sample(now time.Time, total int64, sources *deliveryStats) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count > 0 {
		last := h.points[0]
		gap := now.Sub(last.at)
		if gap < time.Millisecond || gap > dashboardActivityFresh || total < last.total {
			h.count = 0
		}
	}
	for h.count > 0 && now.Sub(h.points[h.count-1].at) > dashboardActivityWindow {
		h.count--
	}
	h.count = min(h.count+1, len(h.points))
	copy(h.points[1:h.count], h.points[:h.count-1])
	h.points[0] = dashboardActivityPoint{now, total}
	h.known = sources != nil && sources.UnknownBytes == 0
	if h.known {
		h.sources = *sources
	}
}

// Concurrent readers can finish in a different order than they acquire
// the lock. Keep the eight newest by completion time.
func (h *dashboardActivityHistory) recordStall(nowN, durationMS int64, afterSeek bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, event := range h.stalls {
		if nowN >= event.at {
			copy(h.stalls[i+1:], h.stalls[i:])
			h.stalls[i] = dashboardStallEvent{nowN, durationMS, afterSeek}
			return
		}
	}
}

func (h *dashboardActivityHistory) snapshot(now time.Time, ahead *int64) (*dashboardActivity, []dashboardStall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var stalls []dashboardStall
	for _, event := range h.stalls {
		if event.at == 0 {
			break
		}
		if age := now.UnixNano() - event.at; age >= 0 {
			stalls = append(stalls, dashboardStall{time.Duration(age).Milliseconds(), event.durationMS, event.afterSeek})
		}
	}
	if h.count < 2 {
		return nil, stalls
	}
	last, prev := h.points[0], h.points[1]
	age := now.Sub(last.at)
	if age < 0 || age > dashboardActivityFresh {
		return nil, stalls
	}
	rate := func(base dashboardActivityPoint) int64 {
		// Use elapsed time for the whole interval so delayed ticks do not
		// receive the same weight as shorter ones.
		delta := last.total - base.total
		if delta == 0 {
			return 0
		}
		return max(1, int64(float64(delta)/last.at.Sub(base.at).Seconds()))
	}
	a := &dashboardActivity{
		AgeMS: age.Milliseconds(), IntervalMS: last.at.Sub(prev.at).Milliseconds(),
		DeliveryBps: rate(prev), AverageBps: rate(h.points[h.count-1]),
	}
	if ahead != nil && *ahead >= 0 && a.DeliveryBps > 0 && a.AverageBps > 0 {
		seconds := *ahead / a.AverageBps
		a.BufferSeconds = &seconds
	}
	if h.known {
		ram, disk, fetch := h.sources.RAMBytes, h.sources.WarmupHeadBytes+h.sources.WarmupTailBytes+h.sources.RollingBytes, h.sources.FetchBytes
		a.RAMBytes, a.DiskBytes, a.FetchBytes = &ram, &disk, &fetch
	}
	return a, stalls
}

func sampleDashboardActivity(now time.Time) {
	sessions.Range(func(_, v any) bool {
		s := v.(*TTFFSession)
		if !s.closed.Load() {
			d := s.deliverySnapshot()
			s.activity.sample(now, d.TorrentBytes, &d)
		}
		return true
	})
	// Each Usenet handle counts only successful FUSE replies. Sample all
	// live handles, including those outside the current dashboard row cap.
	_, handles := liveUsenetSessions(math.MaxInt)
	for _, s := range handles {
		s.mu.Lock()
		total := s.view.BytesServed
		s.mu.Unlock()
		s.activity.sample(now, total, nil)
	}
}

func runDashboardActivity(stop <-chan struct{}) {
	ticker := time.NewTicker(dashboardActivityTick)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			sampleDashboardActivity(time.Now())
		}
	}
}

func (row *dashboardSession) fillActivity(v sessionView) {
	current, ok := sessions.Load(v.Path)
	if !ok {
		return
	}
	s := current.(*TTFFSession)
	if s.id != v.ID || s.hash != v.Hash || s.closed.Load() {
		return
	}
	row.Activity, row.RecentStalls = s.activity.snapshot(time.Now(), v.AheadBytes)
}
