package daemon

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDashboardActivityRates(t *testing.T) {
	var h dashboardActivityHistory
	start := time.Now()
	ahead := int64(100)
	h.sample(start, 10, nil)
	if a, _ := h.snapshot(start, &ahead); a != nil {
		t.Fatal("one observation produced a rate")
	}
	h.sample(start.Add(2*time.Second), 210, nil)
	h.sample(start.Add(5*time.Second), 240, nil)
	a, _ := h.snapshot(start.Add(5500*time.Millisecond), &ahead)
	if a == nil || a.AgeMS != 500 || a.IntervalMS != 3000 || a.DeliveryBps != 10 || a.AverageBps != 46 || a.BufferSeconds == nil || *a.BufferSeconds != 2 {
		t.Fatalf("unexpected activity %+v", a)
	}
	if a.RAMBytes != nil || a.DiskBytes != nil || a.FetchBytes != nil {
		t.Fatal("invented source split")
	}
	a, _ = h.snapshot(start.Add(5*time.Second), nil)
	if a.BufferSeconds != nil {
		t.Fatal("invented buffer")
	}
	h.sample(start.Add(7*time.Second), 240, nil)
	a, _ = h.snapshot(start.Add(7*time.Second), &ahead)
	if a == nil || a.DeliveryBps != 0 || a.AverageBps == 0 || a.BufferSeconds != nil {
		t.Fatal("idle rate or buffer")
	}
}

func TestDashboardActivityWindow(t *testing.T) {
	var h dashboardActivityHistory
	start := time.Now()
	for i := 0; i <= 17; i++ {
		total := int64(i * 2)
		if i >= 3 {
			total += 300
		}
		h.sample(start.Add(time.Duration(i)*2*time.Second), total, nil)
		if i >= 16 {
			a, _ := h.snapshot(start.Add(time.Duration(i)*2*time.Second), nil)
			if a == nil || a.DeliveryBps != 1 || a.AverageBps != 11 {
				t.Fatalf("window at %d: %+v", i, a)
			}
		}
	}
	now := start.Add(36 * time.Second)
	h.sample(now, 336, nil)
	if a, _ := h.snapshot(now, nil); a == nil || a.AverageBps != 1 {
		t.Fatalf("old burst still counted: %+v", a)
	}
	// The cap is elapsed time, even when fewer than fifteen intervals fit.
	var slow dashboardActivityHistory
	for i := 0; i <= 6; i++ {
		total := int64(i * 6)
		if i > 0 {
			total += 600
		}
		slow.sample(start.Add(time.Duration(i)*6*time.Second), total, nil)
	}
	if a, _ := slow.snapshot(now, nil); a == nil || a.AverageBps != 1 {
		t.Fatalf("window exceeded 30 seconds: %+v", a)
	}
}

func TestDashboardActivityFreshness(t *testing.T) {
	var h dashboardActivityHistory
	start := time.Now()
	h.sample(start, 0, nil)
	now := start.Add(6 * time.Second)
	h.sample(now, 120, nil)
	a, _ := h.snapshot(now.Add(6*time.Second), nil)
	if a == nil || a.AgeMS != 6000 || a.IntervalMS != 6000 || a.DeliveryBps != 20 {
		t.Fatalf("boundary %+v", a)
	}
	for _, age := range []time.Duration{-time.Nanosecond, 6*time.Second + time.Nanosecond} {
		if a, _ := h.snapshot(now.Add(age), nil); a != nil {
			t.Fatal("stale or future data")
		}
	}
	for _, gap := range []time.Duration{6*time.Second + time.Nanosecond, -time.Second, 0, time.Millisecond - time.Nanosecond} {
		now = now.Add(gap)
		h.sample(now, 130, nil)
		if a, _ := h.snapshot(now, nil); a != nil {
			t.Fatalf("invalid interval %s accepted", gap)
		}
	}
	now = now.Add(time.Millisecond)
	h.sample(now, 131, nil)
	if a, _ := h.snapshot(now, nil); a == nil || a.IntervalMS != 1 || a.AverageBps != 1000 {
		t.Fatal("incorrect restart")
	}
	now = now.Add(time.Second)
	h.sample(now, 1, nil)
	if a, _ := h.snapshot(now, nil); a != nil {
		t.Fatal("counter reset produced a rate")
	}
}

func TestDashboardActivityProjection(t *testing.T) {
	setupDashboardPlayback(t)
	s := openAheadSession("/private/movie.mkv", 1000, 1, -1, time.Minute)
	s.hash = dashboardTestHash
	now := time.Now()
	s.delivered[srcRACacheHit].Store(80)
	s.bytesRead.Store(9000)
	sampleDashboardActivity(now.Add(-2 * time.Second))
	if _, ok := dashboardRows(t, 1, true)[0].(map[string]any)["activity"]; ok {
		t.Fatal("baseline visible")
	}
	s.delivered[srcWarmupHead].Store(50)
	s.delivered[srcWarmupTail].Store(30)
	s.delivered[srcFetchBlock].Store(120)
	sampleDashboardActivity(now)
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	activity, ok := row["activity"].(map[string]any)
	if !ok || len(activity) != 8 || activity["delivery_bps"] != float64(100) || activity["average_bps"] != float64(100) ||
		activity["ram_bytes"] != float64(80) || activity["disk_bytes"] != float64(80) || activity["fetch_bytes"] != float64(120) || activity["buffer_seconds"] != nil {
		t.Fatalf("unexpected delivery projection: %v", activity)
	}
	if _, ok := row["recent_stalls"]; ok {
		t.Fatal("invented stalls")
	}
	if len(dashboardRows(t, 1, false)) != 0 {
		t.Fatal("open listener exposed observations")
	}
	s.delivered[srcUnknown].Store(5)
	sampleDashboardActivity(now.Add(time.Second))
	a, _ := s.activity.snapshot(now.Add(time.Second), nil)
	if a == nil || a.RAMBytes != nil || a.DiskBytes != nil || a.FetchBytes != nil {
		t.Fatal("unknown bytes exposed incomplete split")
	}
}

func TestDashboardActivityStalls(t *testing.T) {
	setupDashboardPlayback(t)
	s := openAheadSession("/m/stalls.mkv", 1000, 1, -1, time.Minute)
	s.hash = dashboardTestHash
	old := ttffNow
	t.Cleanup(func() { ttffNow = old })
	now := time.Now().Add(-20 * time.Second)
	ttffNow = func() time.Time { return now }
	s.recordRead(srcRACacheHit, ttffStallDuration, 0, 0)
	if _, events := s.activity.snapshot(now, nil); len(events) != 0 {
		t.Fatal("threshold counted as stall")
	}
	for i := 0; i < 10; i++ {
		now = now.Add(time.Second)
		d := ttffStallDuration + time.Duration(i+1)*time.Millisecond
		if i == 9 {
			s.seekArmedAt.Store(now.Add(-d).UnixNano())
		}
		s.recordRead(srcRACacheHit, d, 0, 0)
	}
	// An earlier completion can reach the history after a newer one.
	s.activity.recordStall(now.Add(-time.Minute).UnixNano(), 2000, false)
	a, events := s.activity.snapshot(now, nil)
	if a != nil || len(events) != 8 || s.stallCount.Load() != 10 {
		t.Fatal("stalls depend on sampler or exceed bound")
	}
	for i, e := range events {
		if e.AgeMS != int64(i*1000) || e.DurationMS != int64(1010-i) || e.AfterSeek != (i == 0) {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
	row := dashboardRows(t, 1, true)[0].(map[string]any)
	list, ok := row["recent_stalls"].([]any)
	if !ok || len(list) != 8 || list[0].(map[string]any)["after_seek"] != true {
		t.Fatal("stall timeline absent")
	}
	views := openSessionViews(time.Now())
	data, err := json.Marshal(views)
	if err != nil || strings.Contains(string(data), "recent_stalls") {
		t.Fatal("general session shape changed")
	}
	s.closed.Store(true)
	if dashboardPlayback(views, nil)[0].RecentStalls != nil {
		t.Fatal("closed session visible")
	}
	replacement := openAheadSession(s.path, 1000, 1, -1, time.Minute)
	replacement.id = s.id + 1
	replacement.hash = s.hash
	replacement.activity.recordStall(now.UnixNano(), 2000, false)
	if dashboardPlayback(views, nil)[0].RecentStalls != nil {
		t.Fatal("replacement session exposed")
	}
}

func TestDashboardActivityConcurrent(t *testing.T) {
	var h dashboardActivityHistory
	var wg sync.WaitGroup
	now := time.Now()
	wg.Go(func() {
		for i := 0; i < 200; i++ {
			h.sample(now.Add(time.Duration(i)*time.Second), int64(i*10), nil)
		}
	})
	wg.Go(func() {
		for i := 0; i < 200; i++ {
			h.recordStall(now.Add(time.Duration(i)*time.Second).UnixNano(), 2000, true)
		}
	})
	wg.Go(func() {
		for i := 0; i < 200; i++ {
			h.snapshot(now.Add(time.Duration(i)*time.Second), nil)
		}
	})
	wg.Wait()
	stop := make(chan struct{})
	close(stop)
	done := make(chan struct{})
	go func() { defer close(done); runDashboardActivity(stop) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sampler ignored shutdown")
	}
}

func TestDashboardActivitySmallPositiveRate(t *testing.T) {
	var h dashboardActivityHistory
	now := time.Now()
	h.sample(now.Add(-2*time.Second), 0, nil)
	h.sample(now, 1, nil)
	a, _ := h.snapshot(now, nil)
	if a == nil || a.DeliveryBps != 1 || a.AverageBps != 1 {
		t.Fatalf("positive delivery shown as idle: %+v", a)
	}
}
