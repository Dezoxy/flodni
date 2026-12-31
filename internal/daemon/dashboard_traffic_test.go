package daemon

import (
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/rolling"
	"flodni/internal/usenet"
)

func resetDashboardTraffic(t *testing.T) {
	t.Helper()
	prev := processTraffic
	processTraffic = new(dashboardTrafficSampler)
	t.Cleanup(func() { processTraffic = prev })
}

func TestDashboardTrafficFields(t *testing.T) {
	setupDashboardPlayback(t)
	resetDashboardTraffic(t)
	got := getDashboard(t)
	if _, ok := got["traffic"]; ok {
		t.Fatal("rates before sampling")
	}
	if _, ok := got["io"]; ok {
		t.Fatal("totals before sampling")
	}
	now := time.Now()
	processTraffic.observe(now.Add(-2500*time.Millisecond), dashboardIO{})
	got = getDashboard(t)
	if _, ok := got["traffic"]; ok {
		t.Fatal("baseline produced rates")
	}
	if len(got["io"].(map[string]any)) != 19 || got["usenet"].(map[string]any)["enabled"] != false {
		t.Fatal("missing counters while disabled")
	}
	sample := dashboardIOFrom(100, deliveryStats{
		TorrentBytes: 80, UsenetBytes: 20, RAMBytes: 25, WarmupHeadBytes: 5, WarmupTailBytes: 10,
		FetchBytes: 30, UnknownBytes: 10,
		UsenetRAMBytes: 3, UsenetDiskBytes: 5, UsenetNetworkBytes: 8, UsenetUnknownBytes: 4,
	}, usenet.TrafficStats{
		DownloadedBytes: 125, DownloadedArticles: 7, ConnectedSockets: 4, ActiveTransfers: 2,
		DiskHits: 11, DiskMisses: 12, RAMHits: 13, RAMMisses: 14,
		ServedBytes: 90, ServedDiskBytes: 15, ServedRAMBytes: 16, ServedNetworkBytes: 17,
	})
	sample.routes.ramFill, sample.routes.ramEvicted, sample.routes.diskWrite = 50, 25, 75
	sample.routes.demand, sample.routes.verified, sample.routes.unobserved, sample.routes.readAhead = 100, 40, 35, 45
	processTraffic.observe(now, sample)
	got = getDashboard(t)
	wantIO := map[string]any{
		"torrent_bytes": 100.0, "usenet_bytes": 125.0, "torrent_delivery_bytes": 80.0, "usenet_delivery_bytes": 20.0,
		"ram_bytes": 25.0, "disk_bytes": 15.0, "fetch_bytes": 30.0, "unknown_bytes": 10.0,
		"downloaded_articles": 7.0, "connected_sockets": 4.0, "active_transfers": 2.0,
		"usenet_disk_hits": 11.0, "usenet_disk_misses": 12.0, "usenet_ram_hits": 13.0, "usenet_ram_misses": 14.0,
		"usenet_served_bytes": 90.0, "usenet_disk_bytes": 15.0, "usenet_ram_bytes": 16.0, "usenet_network_bytes": 17.0,
	}
	rates := got["traffic"].(map[string]any)
	age := rates["age_ms"].(float64)
	wantRates := map[string]any{
		"age_ms": age, "interval_ms": 2500.0, "torrent_bps": 40.0, "usenet_bps": 50.0, "delivery_bps": 40.0,
		"torrent_delivery_bps": 32.0, "usenet_delivery_bps": 8.0, "ram_bps": 10.0, "disk_bps": 6.0, "fetch_bps": 12.0,
		"history": []any{[]any{age, 2500.0, 40.0, 50.0, 40.0, 10.0, 6.0}},
		"route_history": []any{[]any{age, 2500.0, 32.0, 8.0, 12.0, 4.0, 20.0, 10.0, 30.0,
			40.0, 16.0, 14.0, 18.0, 1.0, 2.0, 3.0, 1.0}},
	}
	if age < 0 || age > 6000 || !reflect.DeepEqual(got["io"], wantIO) || !reflect.DeepEqual(rates, wantRates) {
		t.Fatalf("unexpected fields: io=%v traffic=%v", got["io"], rates)
	}
}

type trafficRollingStore struct {
	rollingFixture
	stats rolling.Stats
}

func (s *trafficRollingStore) Stats() rolling.Stats { return s.stats }

func TestDashboardTrafficDiskRoutes(t *testing.T) {
	setupDashboardPlayback(t)
	resetDashboardTraffic(t)
	store := &trafficRollingStore{stats: rolling.Stats{SavedBytes: 100, WrittenBytes24h: 300}}
	old := activeRolling.Swap(newRollingCache(store))
	t.Cleanup(func() { activeRolling.Store(old) })
	now := time.Now()
	processTraffic.observe(now.Add(-2500*time.Millisecond), readDashboardIO())

	// Only the returned prefix counts. Neither lookup hits nor budget
	// charges measure published writes or successful FUSE replies.
	var request deliveryRequest
	request.parts[0] = deliveryPart{src: srcWarmupHead, n: 5}
	request.parts[1] = deliveryPart{src: srcWarmupTail, n: 4}
	request.parts[2] = deliveryPart{src: srcRollingHit, n: 20}
	request.count = 3
	request.commit(15)
	store.stats = rolling.Stats{SavedBytes: 118, WrittenBytes24h: 20, HitsBytes: 1000}
	processTraffic.observe(now, readDashboardIO())
	store.stats.SavedBytes += 500 // HTTP must return the published observation.
	rates := getDashboard(t)["traffic"].(map[string]any)
	want := map[string]any{"warmup_bps": 3.0, "rolling_bps": 2.0, "rolling_write_bps": 7.0}
	if rates["disk_bps"] != 6.0 || !reflect.DeepEqual(rates["disk_routes"], want) {
		t.Fatalf("incorrect disk rates: %v", rates)
	}
}

func TestDashboardTrafficDiskRouteGaps(t *testing.T) {
	sample := func(head, tail, rolling, saved int64) dashboardIO {
		io := dashboardIOFrom(0, deliveryStats{
			WarmupHeadBytes: head, WarmupTailBytes: tail, RollingBytes: rolling,
			TorrentBytes: head + tail + rolling,
		}, usenet.TrafficStats{})
		io.disk.ready, io.disk.saved = true, saved
		return io
	}
	before := sample(5, 5, 5, 10)
	unavailable := before
	unavailable.disk.ready = false
	inconsistent := sample(7, 5, 5, 10)
	inconsistent.DiskBytes++
	inconsistent.TorrentDeliveryBytes++
	for _, tc := range []struct {
		name        string
		first, next dashboardIO
	}{
		{"missing baseline", unavailable, before},
		{"store unavailable", before, unavailable},
		{"head reset", before, sample(4, 8, 5, 10)},
		{"tail reset", before, sample(8, 4, 5, 10)},
		{"rolling reset", before, sample(8, 5, 4, 10)},
		{"saved reset", before, sample(7, 5, 5, 9)},
		{"unsafe write rate", before, sample(7, 5, 5, 10+1<<54)},
		{"inconsistent disk delta", before, inconsistent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s dashboardTrafficSampler
			now := time.Unix(100, 0)
			s.observe(now.Add(-2*time.Second), tc.first)
			s.observe(now, tc.next)
			got := s.snapshot(now).Traffic
			if got == nil || got.DiskRoutes != nil || len(got.History) != 1 || len(got.RouteHistory) != 1 {
				t.Fatalf("invalid disk split affected existing traffic: %+v", got)
			}
			now = now.Add(2 * time.Second)
			s.observe(now, tc.next)
			got = s.snapshot(now).Traffic
			if tc.next.disk.ready && (got.DiskRoutes == nil || *got.DiskRoutes != (dashboardDiskRoutes{})) {
				t.Fatalf("missing idle recovery: %+v", got)
			}
		})
	}
}

func TestDashboardTrafficDelivery(t *testing.T) {
	useEngineReadPath(t)
	resetSessionState(t)
	resetDashboardTraffic(t)
	h := engineHandle("/private/movie.mkv", 100*mb)
	sessions.Store(h.path, &TTFFSession{path: h.path, hash: h.hash, size: h.size})
	lib, err := usenet.Open(t.TempDir(), &deliveryArticles{})
	if err != nil {
		t.Fatal(err)
	}
	release, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	video := &usenetVideo{lib: lib, file: release.Files[0]}
	handle := openSequentialUsenet(t, video)
	before := readDashboardIO()
	readBytes(t, h, 256*1024, 0)
	readBytes(t, h, 1024, 0)
	readSequentialUsenet(t, video, handle, 2, 4, 4)
	now := time.Now()
	processTraffic.observe(now.Add(-2*time.Second), before)
	processTraffic.observe(now, readDashboardIO())
	// HTTP must return the published observation even after further reads.
	readSequentialUsenet(t, video, handle, 6, 4, 2)
	got := getDashboard(t)
	if got["sessions_visible"] != false || len(got["sessions"].([]any)) != 0 {
		t.Fatal("individual data leaked")
	}
	io := got["io"].(map[string]any)
	rates := got["traffic"].(map[string]any)
	route := rates["route_history"].([]any)[0].([]any)
	if route[2] != float64(257*512) || route[3] != 2.0 || route[4] != float64(256*512) ||
		route[6] == 0.0 || route[9] != float64(256*512) || route[16] != 2.0 {
		t.Fatalf("incorrect sampled route rates: %v", route)
	}
	if io["torrent_delivery_bytes"] != float64(before.TorrentDeliveryBytes+257*1024) ||
		io["usenet_delivery_bytes"] != float64(before.UsenetDeliveryBytes+4) ||
		io["usenet_served_bytes"] != float64(before.UsenetServedBytes+4) ||
		rates["delivery_bps"] != float64(257*512+2) || rates["fetch_bps"] != float64(256*512) || rates["ram_bps"] != 512.0 {
		t.Fatalf("incorrect FUSE totals or rates: %v %v", io, rates)
	}
}

func TestDashboardTrafficGaps(t *testing.T) {
	setupDashboardPlayback(t)
	resetDashboardTraffic(t)
	now := time.Now()
	for _, age := range []time.Duration{10 * time.Second, 8 * time.Second} {
		processTraffic.observe(now.Add(-age), dashboardIO{})
	}
	stale := getDashboard(t)
	for _, key := range []string{"io", "traffic"} {
		if _, ok := stale[key]; ok {
			t.Fatalf("stale %s", key)
		}
	}
	processTraffic.observe(now, dashboardIO{})
	fresh := getDashboard(t)
	if fresh["io"] == nil || fresh["traffic"] != nil {
		t.Fatal("gap not respected")
	}
	processTraffic.observe(now.Add(2*time.Second), dashboardIO{})
	end := now.Add(8 * time.Second)
	if s := processTraffic.snapshot(end); s.IO == nil || s.Traffic == nil || s.Traffic.DeliveryBps != 0 {
		t.Fatal("missing idle observation")
	}
	if s := processTraffic.snapshot(end.Add(1)); s.IO != nil || s.Traffic != nil {
		t.Fatal("stale observation")
	}
}

func TestDashboardTrafficSampler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s dashboardTrafficSampler
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() { defer close(done); s.run(stop) }()
		synctest.Wait()
		if got := s.snapshot(time.Now()); got.IO == nil || got.Traffic != nil {
			t.Error("missing startup baseline")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := s.snapshot(time.Now()); got.Traffic == nil || got.Traffic.IntervalMS != 2000 {
			t.Error("missing two-second interval")
		}
		close(stop)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("sampler ignored shutdown")
		}
	})
}

func TestDashboardTrafficConcurrent(t *testing.T) {
	var s dashboardTrafficSampler
	var wg sync.WaitGroup
	now := time.Now().Add(2 * time.Second)
	wg.Go(func() {
		for i := range 100 {
			s.observe(now.Add(time.Duration(i)*time.Second), dashboardIO{TorrentBytes: uint64(i + 1)})
		}
	})
	wg.Go(func() {
		for i := range 100 {
			_ = s.snapshot(now.Add(time.Duration(i) * time.Second))
		}
	})
	wg.Wait()
}
