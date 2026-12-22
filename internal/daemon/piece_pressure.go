package daemon

import (
	"sync/atomic"
	"time"

	"flodni/internal/gostorm/torr/storage/torrstor"
)

// One process-wide sample for all torrents. Readers and warmers only load
// the result, never walk caches or trim buffers on their own paths.
var piecePressure piecePressureState

type piecePressureState struct {
	budget  atomic.Int64
	active  atomic.Bool
	trimmed atomic.Int64
}

// startPiecePressure runs once at daemon startup. A zero budget is disabled.
func startPiecePressure(limitBytes int64, stop <-chan struct{}) {
	piecePressure.start(limitBytes, stop, torrstor.SamplePieceBudget)
}

func (p *piecePressureState) start(limit int64, stop <-chan struct{}, sample func(int64) (int64, int64)) {
	if limit <= 0 {
		return
	}
	p.budget.Store(limit)
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		defer p.active.Store(false)
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				retained, trimmed := sample(limit)
				p.trimmed.Add(trimmed)
				p.active.Store(retained >= limit)
			}
		}
	}()
}
