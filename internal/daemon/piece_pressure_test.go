package daemon

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPiecePressureDisabled(t *testing.T) {
	var p piecePressureState
	stop := make(chan struct{})
	defer close(stop)
	for _, limit := range []int64{0, -1} {
		if n := testing.AllocsPerRun(100, func() {
			p.start(limit, stop, func(int64) (int64, int64) {
				panic("sampled with budget off")
			})
		}); n != 0 || p.budget.Load() != 0 || p.active.Load() {
			t.Fatalf("disabled limit %d allocated %v times or activated pressure", limit, n)
		}
	}
}

func TestPiecePressureSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p piecePressureState
		stop := make(chan struct{})
		var calls atomic.Int32
		p.start(100, stop, func(budget int64) (int64, int64) {
			if budget != 100 {
				t.Errorf("budget = %d", budget)
			}
			switch calls.Add(1) {
			case 1:
				return 100, 8
			case 2:
				return 120, 0
			case 3:
				return 99, 22
			default:
				return 110, 0
			}
		})
		check := func(n int32, active bool, trimmed int64) {
			t.Helper()
			synctest.Wait()
			if calls.Load() != n || p.active.Load() != active || p.trimmed.Load() != trimmed {
				t.Fatalf("calls=%d active=%t trimmed=%d", calls.Load(), p.active.Load(), p.trimmed.Load())
			}
		}
		check(0, false, 0)
		if p.budget.Load() != 100 {
			t.Error("budget missing until first sample")
		}
		time.Sleep(500*time.Millisecond - time.Nanosecond)
		check(0, false, 0)
		time.Sleep(time.Nanosecond)
		check(1, true, 8)
		time.Sleep(500 * time.Millisecond)
		check(2, true, 8)
		time.Sleep(500 * time.Millisecond)
		check(3, false, 30)
		time.Sleep(500 * time.Millisecond)
		check(4, true, 30)
		close(stop)
		time.Sleep(time.Second)
		check(4, false, 30)
	})
}
