package daemon

import (
	"sync/atomic"
	"time"

	"flodni/internal/warmup"
)

const filesystemInterval = 30 * time.Second

type dashboardFilesystem struct {
	CapacityBytes  int64 `json:"capacity_bytes"`
	AvailableBytes int64 `json:"available_bytes"`
	FreeBytes      int64 `json:"free_bytes"`
	AgeSeconds     int64 `json:"age_seconds"`
}

type filesystemSample struct {
	at    time.Time
	stats warmup.FilesystemStats
}

type filesystemObserver struct {
	latest atomic.Pointer[filesystemSample]
}

var cacheFilesystem filesystemObserver

// One sampler bounds outstanding work even if a filesystem stops responding.
// Date each sample at the beginning of the call so slow results age out too.
func (o *filesystemObserver) run(observe func() (warmup.FilesystemStats, bool), stop <-chan struct{}) {
	ticker := time.NewTicker(filesystemInterval)
	defer ticker.Stop()
	defer o.latest.Store(nil)
	for {
		select {
		case <-stop:
			return
		default:
		}
		at := time.Now()
		if stats, ok := observe(); ok {
			o.latest.Store(&filesystemSample{at: at, stats: stats})
		} else {
			o.latest.Store(nil)
		}
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// snapshot runs on the HTTP path and reads only the last observation.
func (o *filesystemObserver) snapshot(now time.Time) *dashboardFilesystem {
	s := o.latest.Load()
	if s == nil {
		return nil
	}
	age := now.Sub(s.at)
	if age < 0 || age > 3*filesystemInterval {
		return nil
	}
	return &dashboardFilesystem{
		CapacityBytes:  s.stats.CapacityBytes,
		AvailableBytes: s.stats.AvailableBytes,
		FreeBytes:      s.stats.FreeBytes,
		AgeSeconds:     int64(age / time.Second),
	}
}
