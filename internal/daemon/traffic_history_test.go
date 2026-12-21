package daemon

import (
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"
)

func TestTrafficHistoryWire(t *testing.T) {
	var h trafficHistory
	start := time.Unix(100, 0)
	h.observe(start, trafficCounters{Torrent: 100})
	if h.snapshot(start) != nil {
		t.Fatal("baseline was reported as idle")
	}
	at := start.Add(2500 * time.Millisecond)
	// With no matching attribution, preserve the original wire format.
	h.observe(at, trafficCounters{
		Torrent: 125, Usenet: 50, TorrentDelivery: 22, UsenetDelivery: 4,
		RAM: 5, Disk: 10, Fetch: 6,
	})
	raw, err := json.Marshal(h.snapshot(at.Add(125 * time.Millisecond)))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"age_ms":125,"interval_ms":2500,"torrent_bps":10,"usenet_bps":20,"delivery_bps":10,"torrent_delivery_bps":8,"usenet_delivery_bps":1,"ram_bps":2,"disk_bps":4,"fetch_bps":2,"history":[[125,2500,10,20,10,2,4]]}`
	if string(raw) != want {
		t.Fatalf("got %s, want %s", raw, want)
	}
	if h.snapshot(at.Add(-time.Millisecond)) != nil || h.snapshot(at.Add(6*time.Second)) == nil || h.snapshot(at.Add(6*time.Second+1)) != nil {
		t.Error("freshness boundary did not reject future and stale samples")
	}
}

func TestTrafficHistoryGaps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		next    trafficCounters
	}{
		{"reset", 2 * time.Second, trafficCounters{Torrent: 10, Fetch: 1}},
		{"delayed", 6*time.Second + time.Millisecond, trafficCounters{Torrent: 10, Fetch: 2}},
		{"overflow", time.Millisecond, trafficCounters{Torrent: math.MaxUint64, Fetch: 2}},
		{"unsafe rate", 2 * time.Second, trafficCounters{Torrent: math.MaxUint64, Fetch: 2}},
		{"unsafe combined rate", 2 * time.Second, trafficCounters{Torrent: 10, Fetch: 2, TorrentDelivery: 1 << 53, UsenetDelivery: 1 << 53}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h trafficHistory
			at := time.Unix(100, 0)
			h.observe(at, trafficCounters{})
			at = at.Add(2 * time.Second)
			h.observe(at, trafficCounters{Torrent: 10, Fetch: 2})
			at = at.Add(tc.elapsed)
			h.observe(at, tc.next)
			if h.snapshot(at) != nil {
				t.Fatal("invalid interval produced a rate")
			}
			at = at.Add(2 * time.Second)
			h.observe(at, tc.next)
			got := h.snapshot(at)
			if got == nil || len(got.History) != 2 || got.History[0] != [7]int64{tc.elapsed.Milliseconds() + 2000, 2000, 5} || got.History[1] != [7]int64{0, 2000} {
				t.Fatalf("missing gap or genuine idle interval: %+v", got)
			}
		})
	}
}

func TestTrafficHistoryPrecision(t *testing.T) {
	var h trafficHistory
	start := time.Unix(100, 0)
	before := uint64(math.MaxUint64 - 2*(1<<53-1))
	h.observe(start, trafficCounters{Torrent: before})
	h.observe(start, trafficCounters{}) // duplicate and out-of-order observations cannot replace the baseline
	h.observe(start.Add(-time.Second), trafficCounters{})
	at := start.Add(2 * time.Second)
	h.observe(at, trafficCounters{Torrent: math.MaxUint64})
	if got := h.snapshot(at); got == nil || got.TorrentBps != 1<<53-1 {
		t.Fatalf("lost precision near counter limit: %+v", got)
	}
}

func TestTrafficHistoryRetentionAndWeighting(t *testing.T) {
	var h trafficHistory
	at := time.Unix(100, 0)
	h.observe(at, trafficCounters{})
	// Two hours of irregular ticks. Each six-second pair serves 60 bytes,
	// with all the traffic in the short interval.
	var c trafficCounters
	for range 1200 {
		at = at.Add(2 * time.Second)
		c.Torrent += 60
		c.routes.ramFill += 60
		h.observe(at, c)
		at = at.Add(4 * time.Second)
		h.observe(at, c)
	}
	got := h.snapshot(at)
	if got == nil || len(got.History) != 55+100 {
		t.Fatalf("expected 55 minute rows and 100 detailed rows: %+v", got)
	}
	for i, row := range got.History {
		if row[0] >= 3600000 || (i > 0 && got.History[i-1][0] != row[0]+row[1]) {
			t.Fatalf("gap, overlap or expired row %d: %v", i, row)
		}
		route := got.RouteHistory[i]
		if route == nil || route[0] != row[0] || route[1] != row[1] || route[6] != row[2] {
			t.Fatalf("misaligned or unweighted routes at row %d: %v", i, route)
		}
		if i < 55 && (row[1] != 60000 || row[2] != 10) {
			t.Fatalf("coarse point %d was not weighted by duration: %v", i, row)
		}
		if i >= 55 && !((row[1] == 2000 && row[2] == 30) || (row[1] == 4000 && row[2] == 0)) {
			t.Fatalf("lost detail at row %d: %v", i, row)
		}
	}
	got.History[0][2] = -1
	if h.snapshot(at).History[0][2] != 10 {
		t.Error("snapshot leaked mutable ring storage")
	}
}

func TestTrafficHistoryBoundedAcrossGaps(t *testing.T) {
	var h trafficHistory
	at := time.Unix(100, 0)
	for range 500 {
		h.observe(at, trafficCounters{})
		at = at.Add(2 * time.Second)
		h.observe(at, trafficCounters{Torrent: 20})
		at = at.Add(2 * time.Second)
	}
	got := h.snapshot(at)
	if got == nil || len(got.History) == 0 || len(got.History) > 256 {
		t.Fatalf("invalid history size: %+v", got)
	}
	for i, row := range got.History {
		if row[1] != 2000 || row[2] != 10 || i > 0 && got.History[i-1][0]-row[0] != 4000 {
			t.Fatalf("bridged a reset at row %d: %v", i, row)
		}
	}
}

func TestTrafficHistoryConcurrent(t *testing.T) {
	var h trafficHistory
	start := time.Unix(100, 0)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 1801 {
			h.observe(start.Add(time.Duration(i)*trafficSampleInterval), trafficCounters{Torrent: uint64(i * 4)})
		}
	})
	for range 3 {
		wg.Go(func() {
			for i := range 1801 {
				if s := h.snapshot(start.Add(time.Duration(i) * trafficSampleInterval)); s != nil && (s.TorrentBps != 2 || len(s.History) > 256) {
					t.Errorf("inconsistent sample: %+v", s)
					return
				}
			}
		})
	}
	wg.Wait()
	s := h.snapshot(start.Add(time.Hour))
	if s == nil || len(s.History) != 55+150 {
		t.Fatalf("expected 55 minute rows and 150 two-second rows: %+v", s)
	}
	for i, row := range s.History {
		if row[2] != 2 || i < 55 && row[1] != 60000 || i >= 55 && row[1] != 2000 {
			t.Fatalf("unexpected row %d: %v", i, row)
		}
	}
}

func TestTrafficHistoryForgetsExpiredRowsDuringGap(t *testing.T) {
	var h trafficHistory
	start := time.Unix(100, 0)
	for i := range 182 {
		h.observe(start.Add(time.Duration(i)*trafficSampleInterval), trafficCounters{Torrent: uint64(i * 4)})
	}
	if h.older.n == 0 || h.detail.n == 0 {
		t.Fatal("expected data in both rings")
	}
	at := start.Add(181*trafficSampleInterval + time.Hour)
	h.observe(at, trafficCounters{Torrent: 1000})
	for _, ring := range []*trafficRing{&h.older, &h.detail} {
		if ring.n != 0 {
			t.Fatalf("retained %d expired rows", ring.n)
		}
		for _, row := range ring.rows {
			if row != (trafficWindow{}) {
				t.Fatal("expired counter endpoints remain in storage")
			}
		}
	}
}

func TestTrafficHistoryRouteWire(t *testing.T) {
	var h trafficHistory
	at := time.Unix(100, 0)
	h.observe(at, trafficCounters{})
	at = at.Add(2500 * time.Millisecond)
	h.observe(at, trafficCounters{TorrentDelivery: 22, RAM: 5, Disk: 10, Fetch: 7})
	raw, err := json.Marshal(h.snapshot(at.Add(125 * time.Millisecond)))
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Routes json.RawMessage `json:"route_history"`
	}
	if err := json.Unmarshal(raw, &sample); err != nil {
		t.Fatal(err)
	}
	if string(sample.Routes) != `[[125,2500,8,0,2,0,0,0,0,0,0,0,0,0,0,0,0]]` {
		t.Fatalf("unexpected route history: %s", sample.Routes)
	}
}

func TestTrafficHistoryRouteGaps(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after uint64
	}{
		{"reset", 4, 2}, {"unsafe", 0, 1 << 54},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h trafficHistory
			at := time.Unix(100, 0)
			observe := func(fill uint64) {
				at = at.Add(2 * time.Second)
				h.observe(at, trafficCounters{routes: routeCounters{ramFill: fill}})
			}
			observe(tc.before)
			observe(tc.before + 1)
			observe(tc.after + 1)
			if got := h.snapshot(at); got == nil || len(got.History) != 2 || got.RouteHistory != nil {
				t.Fatal("bad route sample should leave only base traffic")
			}
			observe(tc.after + 11)
			got := h.snapshot(at)
			if len(got.RouteHistory) != 3 || got.RouteHistory[0] == nil || got.RouteHistory[1] != nil ||
				got.RouteHistory[2] == nil || got.RouteHistory[2][6] != 5 {
				t.Fatal("missing recovery or attribution gap")
			}
			for range 180 {
				observe(tc.after + 11)
			}
			got = h.snapshot(at)
			if len(got.RouteHistory) != len(got.History) || got.History[0][1] != 60000 || got.RouteHistory[0] != nil {
				t.Fatal("archive hid a route reset inside a valid minute")
			}
		})
	}
}
