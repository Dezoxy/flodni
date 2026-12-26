package daemon

import (
	"sync"
	"testing"
	"time"
)

func TestDashboardLastReadEnd(t *testing.T) {
	setupDashboardPlayback(t)
	s := openAheadSession("/private/read.mkv", 100, 0, 20, time.Minute)
	s.hash = dashboardTestHash
	s.lastEnd.Store(30)
	if len(dashboardRows(t, 1, false)) != 0 {
		t.Fatal("hidden session exposed")
	}
	for _, tc := range []struct {
		name        string
		offset, end int64
		hash        string
		present     bool
	}{
		{"read", 20, 30, dashboardTestHash, true},
		{"zero", 0, 0, dashboardTestHash, true},
		{"at offset", 20, 20, dashboardTestHash, true},
		{"at EOF", 20, 100, dashboardTestHash, true},
		{"past EOF", 20, 101, dashboardTestHash, false},
		{"unread", -1, 30, dashboardTestHash, false},
		{"unknown", 20, 30, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.hash = tc.hash
			s.lastOff.Store(tc.offset)
			s.lastEnd.Store(tc.end)
			s.lastDelivery = deliveredRange{off: tc.offset, end: tc.end, at: time.Now().UnixNano()}
			row := dashboardRows(t, 1, true)[0].(map[string]any)
			end, ok := row["last_read_end"]
			if ok != tc.present || ok && end != float64(tc.end) {
				t.Errorf("last_read_end = %v, present %t", end, ok)
			}
		})
	}
}

func TestDashboardLastReadEndAbsentOrInconsistent(t *testing.T) {
	setupDashboardPlayback(t)
	off, early, negative := int64(20), int64(19), int64(-1)
	for _, v := range []sessionView{
		{LastReadOffset: &off},
		{LastReadEnd: &off},
		{LastReadOffset: &off, LastReadEnd: &early},
		{LastReadOffset: &negative, LastReadEnd: &off},
	} {
		v.Hash, v.Size = dashboardTestHash, 100
		v.SessionAgeSeconds = new(int64)
		if dashboardPlayback([]sessionView{v}, nil)[0].LastReadEnd != nil {
			t.Error("invalid end forwarded")
		}
	}
}

func TestDashboardLastReadEndConcurrentSeeks(t *testing.T) {
	setupDashboardPlayback(t)
	s := &TTFFSession{size: 100 * mb, hash: dashboardTestHash}
	s.recordRead(srcWarmupHead, time.Millisecond, 64, 128)
	// Two handles read disjoint ranges in opposite parts of the file.
	// Both a mixed pair and a clamped zero-length range are impossible.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, off := range []int64{128, 64 * mb} {
		wg.Go(func() {
			<-start
			for range 10000 {
				s.recordRead(srcWarmupHead, time.Millisecond, 64, off)
			}
		})
	}
	close(start)
	for range 10000 {
		var view sessionView
		s.fillAhead(&view)
		if view.LastReadOffset == nil || view.LastReadEnd == nil {
			t.Error("lost a completed read")
			break
		}
		off, end := *view.LastReadOffset, *view.LastReadEnd
		if (off != 128 && off != 64*mb) || end != off+64 {
			t.Errorf("mixed read range [%d, %d)", off, end)
			break
		}
	}
	wg.Wait()
}
