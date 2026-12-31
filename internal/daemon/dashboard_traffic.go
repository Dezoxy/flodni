package daemon

import (
	"sync"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/readahead"
	"flodni/internal/usenet"
	"flodni/internal/warmup"
)

type dashboardTrafficSummary struct {
	IO      *dashboardIO      `json:"io,omitempty"`
	Traffic *dashboardTraffic `json:"traffic,omitempty"`
}

// Only these process-wide numbers may appear on an open control port.
// Usenet library reads and successful FUSE replies count different work.
type dashboardIO struct {
	routes routeCounters // sampler only, distinct from Usenet library totals
	disk   diskCounters  // live split only, kept out of both history rings

	TorrentBytes         uint64 `json:"torrent_bytes"`
	UsenetBytes          uint64 `json:"usenet_bytes"`
	TorrentDeliveryBytes uint64 `json:"torrent_delivery_bytes"`
	UsenetDeliveryBytes  uint64 `json:"usenet_delivery_bytes"`
	RAMBytes             uint64 `json:"ram_bytes"`
	DiskBytes            uint64 `json:"disk_bytes"`
	FetchBytes           uint64 `json:"fetch_bytes"`
	UnknownBytes         uint64 `json:"unknown_bytes"`
	DownloadedArticles   uint64 `json:"downloaded_articles"`
	ConnectedSockets     int    `json:"connected_sockets"`
	ActiveTransfers      int    `json:"active_transfers"`
	UsenetDiskHits       uint64 `json:"usenet_disk_hits"`
	UsenetDiskMisses     uint64 `json:"usenet_disk_misses"`
	UsenetRAMHits        uint64 `json:"usenet_ram_hits"`
	UsenetRAMMisses      uint64 `json:"usenet_ram_misses"`
	UsenetServedBytes    uint64 `json:"usenet_served_bytes"`
	UsenetDiskBytes      uint64 `json:"usenet_disk_bytes"`
	UsenetRAMBytes       uint64 `json:"usenet_ram_bytes"`
	UsenetNetworkBytes   uint64 `json:"usenet_network_bytes"`
}

type diskCounters struct {
	head, tail, rolling, saved int64
	ready                      bool
}

func dashboardIOFrom(torrent uint64, d deliveryStats, u usenet.TrafficStats) dashboardIO {
	return dashboardIO{
		disk: diskCounters{head: d.WarmupHeadBytes, tail: d.WarmupTailBytes, rolling: d.RollingBytes},
		routes: routeCounters{
			usenetRAM:  uint64(d.UsenetRAMBytes),
			usenetDisk: uint64(d.UsenetDiskBytes), usenetNetwork: uint64(d.UsenetNetworkBytes),
			usenetUnknown: uint64(d.UsenetUnknownBytes),
		},
		TorrentBytes: torrent, UsenetBytes: u.DownloadedBytes,
		TorrentDeliveryBytes: uint64(d.TorrentBytes), UsenetDeliveryBytes: uint64(d.UsenetBytes),
		RAMBytes: uint64(d.RAMBytes), DiskBytes: uint64(d.WarmupHeadBytes + d.WarmupTailBytes + d.RollingBytes),
		FetchBytes: uint64(d.FetchBytes), UnknownBytes: uint64(d.UnknownBytes),
		DownloadedArticles: u.DownloadedArticles, ConnectedSockets: u.ConnectedSockets, ActiveTransfers: u.ActiveTransfers,
		UsenetDiskHits: u.DiskHits, UsenetDiskMisses: u.DiskMisses, UsenetRAMHits: u.RAMHits, UsenetRAMMisses: u.RAMMisses,
		UsenetServedBytes: u.ServedBytes, UsenetDiskBytes: u.ServedDiskBytes,
		UsenetRAMBytes: u.ServedRAMBytes, UsenetNetworkBytes: u.ServedNetworkBytes,
	}
}

// Only the sampler calls this. Collect pool statistics before taking any
// dashboard lock so HTTP readers never wait for the pools.
func readDashboardIO() dashboardIO {
	u := usenet.TrafficSnapshot()
	io := dashboardIOFrom(torr.UsefulDownloadBytes(), deliverySnapshot(), u)
	store, ready := rollingStats()
	io.disk.saved, io.disk.ready = store.SavedBytes, ready
	r := &io.routes
	r.ramFill, r.ramEvicted = readahead.TrafficTotals()
	r.diskWrite = warmup.WrittenBytes()
	r.demand, r.verified, r.unobserved, r.readAhead = engineRouteTotals()
	return io
}

func (sample *dashboardIO) diskRates(previous *dashboardIO, elapsed time.Duration) *dashboardDiskRoutes {
	a, b := previous.disk, sample.disk
	if !a.ready || !b.ready || a.head < 0 || a.tail < 0 || a.rolling < 0 || a.saved < 0 ||
		b.head < a.head || b.tail < a.tail || b.rolling < a.rolling || b.saved < a.saved {
		return nil
	}
	// Check the split in bytes before rounding each component independently.
	warmup := uint64(b.head-a.head) + uint64(b.tail-a.tail)
	rolling := uint64(b.rolling - a.rolling)
	disk := sample.DiskBytes - previous.DiskBytes
	if warmup > disk || rolling != disk-warmup {
		return nil
	}
	w, okWarmup := trafficRate(warmup, elapsed)
	r, okRolling := trafficRate(rolling, elapsed)
	saved, okSaved := trafficRate(uint64(b.saved-a.saved), elapsed)
	if !okWarmup || !okRolling || !okSaved {
		return nil
	}
	return &dashboardDiskRoutes{WarmupBps: w, RollingBps: r, RollingWriteBps: saved}
}

var processTraffic = new(dashboardTrafficSampler)

type dashboardTrafficSampler struct {
	mu         sync.Mutex // publish gauges, totals and the corresponding rates together
	at         time.Time
	io         *dashboardIO
	diskRoutes *dashboardDiskRoutes
	history    trafficHistory
}

func (s *dashboardTrafficSampler) observe(now time.Time, sample dashboardIO) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.io != nil {
		elapsed := now.Sub(s.at)
		if elapsed < time.Millisecond {
			return
		}
		s.diskRoutes = sample.diskRates(s.io, elapsed)
	}
	sample.routes.unknown = sample.UnknownBytes
	s.history.observe(now, trafficCounters{
		Torrent: sample.TorrentBytes, Usenet: sample.UsenetBytes,
		TorrentDelivery: sample.TorrentDeliveryBytes, UsenetDelivery: sample.UsenetDeliveryBytes,
		RAM: sample.RAMBytes, Disk: sample.DiskBytes, Fetch: sample.FetchBytes,
		routes: sample.routes,
	})
	s.io, s.at = &sample, now
}

func (s *dashboardTrafficSampler) snapshot(now time.Time) dashboardTrafficSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	if age := now.Sub(s.at); s.io == nil || age < 0 || age > trafficStaleAfter {
		return dashboardTrafficSummary{}
	}
	traffic := s.history.snapshot(now)
	if traffic != nil {
		traffic.DiskRoutes = s.diskRoutes
	}
	return dashboardTrafficSummary{IO: s.io, Traffic: traffic}
}

func (s *dashboardTrafficSampler) run(stop <-chan struct{}) {
	ticker := time.NewTicker(trafficSampleInterval)
	defer ticker.Stop()
	for {
		data := readDashboardIO()
		s.observe(time.Now(), data)
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}
