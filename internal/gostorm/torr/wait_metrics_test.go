package torr

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestEngineWaitLifecycleAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(lifecycleGate, 1)
		want := LifecycleWaitStats()
		if err := gate.LockContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		cancelled, stop := context.WithCancel(t.Context())
		stop()
		if gate.TryLock() || gate.LockContext(cancelled) != context.Canceled || LifecycleWaitStats() != want {
			t.Fatal("immediate admission, nonblocking refusal or pre-cancelled wake counted as queued")
		}

		const delay = 250 * time.Millisecond
		for i, expected := range []error{nil, context.Canceled, context.DeadlineExceeded} {
			ctx, cancel := context.WithTimeout(t.Context(), 2*delay)
			done := make(chan error, 1)
			go func() { done <- gate.LockContext(ctx) }()
			synctest.Wait()
			queued := want
			queued.Waiters++
			if got := LifecycleWaitStats(); got != queued {
				t.Errorf("held gate: got %+v, want %+v", got, queued)
			}
			time.Sleep(delay)
			elapsed := delay
			switch expected {
			case nil:
				gate.Unlock()
			case context.Canceled:
				cancel()
			case context.DeadlineExceeded:
				elapsed = 2 * delay
			}
			err := <-done
			cancel()
			if err != expected {
				t.Fatalf("admission returned %v, want %v", err, expected)
			}
			// A successful admission still holds the gate here. Neither lookup
			// nor any work that follows should contribute to queue time.
			time.Sleep(time.Second)
			want.Counts[i]++
			want.Nanos[i] += int64(elapsed)
			if got := LifecycleWaitStats(); got != want || len(gate) != 1 {
				t.Fatalf("after %v got %+v, want %+v and one held slot", expected, got, want)
			}
		}
		gate.Unlock()
	})
}
