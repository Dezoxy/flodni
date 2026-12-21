package torr

import (
	"context"
	"sync/atomic"
	"time"
)

// WaitMetrics records only contended admissions. Finish ends the wait before
// the admitted operation begins, irrespective of how that operation turns out.
type WaitMetrics struct {
	waiters       atomic.Int64
	counts, nanos [3]atomic.Int64
}

var WaitResultNames = [...]string{"acquired", "cancelled", "timeout"}

type WaitStats struct {
	Waiters       int64
	Counts, Nanos [3]int64
}

func (m *WaitMetrics) Start() time.Time {
	m.waiters.Add(1)
	return time.Now()
}

func (m *WaitMetrics) Finish(started time.Time, err error) {
	result := 0
	switch err {
	case context.Canceled:
		result = 1
	case context.DeadlineExceeded:
		result = 2
	}
	m.waiters.Add(-1)
	m.counts[result].Add(1)
	m.nanos[result].Add(time.Since(started).Nanoseconds())
}

func (m *WaitMetrics) Snapshot() (s WaitStats) {
	s.Waiters = m.waiters.Load()
	for i := range WaitResultNames {
		s.Counts[i] = m.counts[i].Load()
		s.Nanos[i] = m.nanos[i].Load()
	}
	return s
}

var lifecycleWaits WaitMetrics

func LifecycleWaitStats() WaitStats { return lifecycleWaits.Snapshot() }
