package daemon

import (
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
