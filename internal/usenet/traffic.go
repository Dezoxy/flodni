package usenet

import (
	"sync"

	"github.com/javi11/nntppool/v5"
)

// TrafficStats holds process totals and current NNTP gauges. DownloadedBytes
// counts decoded, verified BODY payloads across all lanes, excluding wire
// overhead, failed attempts, STAT and consumers reusing an article.
type TrafficStats struct {
	DownloadedBytes    uint64
	DownloadedArticles uint64

	// ServedBytes counts bytes returned by Library.ReadAt, including partial
	// reads. Encrypted reads may combine sources within a block and contribute
	// only to the total, as do callers waiting for a shared download and
	// reads from fetchers without source information.
	ServedBytes        uint64
	ServedDiskBytes    uint64
	ServedRAMBytes     uint64
	ServedNetworkBytes uint64

	// Disk counts playback window lookups. RAM counts immediate article
	// hits and submissions for transfer. Waiters and rejected hints do not
	// cause additional lookups to be counted.
	DiskHits   uint64
	DiskMisses uint64
	RAMHits    uint64
	RAMMisses  uint64

	// Sockets include idle authenticated connections in both pools. Active
	// transfers count outstanding BODY fetch calls, including connection setup.
	ConnectedSockets int
	ActiveTransfers  int
}

var traffic = struct {
	sync.Mutex
	stats TrafficStats
	pools map[*nntppool.Client]struct{}
}{pools: make(map[*nntppool.Client]struct{})}

// TrafficSnapshot reads pool state locally. Closing a provider removes its
// gauges without resetting any process counters.
func TrafficSnapshot() TrafficStats {
	traffic.Lock()
	defer traffic.Unlock()
	s := traffic.stats
	for pool := range traffic.pools {
		for _, provider := range pool.Stats().Providers {
			s.ConnectedSockets += provider.ActiveConnections
		}
	}
	return s
}

type payloadSource uint8

const (
	sourceUnknown payloadSource = iota
	sourceDisk
	sourceRAM
	sourceNetwork
)

func noteServed(source payloadSource, n int) {
	traffic.Lock()
	defer traffic.Unlock()
	traffic.stats.ServedBytes += uint64(n)
	switch source {
	case sourceDisk:
		traffic.stats.ServedDiskBytes += uint64(n)
	case sourceRAM:
		traffic.stats.ServedRAMBytes += uint64(n)
	case sourceNetwork:
		traffic.stats.ServedNetworkBytes += uint64(n)
	}
}

func noteWindowLookup(hit bool) {
	traffic.Lock()
	defer traffic.Unlock()
	if hit {
		traffic.stats.DiskHits++
	} else {
		traffic.stats.DiskMisses++
	}
}

func noteArticleHit() {
	traffic.Lock()
	traffic.stats.RAMHits++
	traffic.Unlock()
}
