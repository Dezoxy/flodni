package usenet

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/javi11/nntppool/v5"
)

func TestBodyHistoryRollover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var h bodyHistory
		if got := h.snapshot(); got != (BodySummary{Latest: "none"}) {
			t.Fatalf("idle = %+v", got)
		}
		h.note(bodyVerified)
		if got := h.snapshot(); got.Samples != 1 || got.Verified != 1 || got.Latest != "verified" ||
			got.AgeSeconds == nil || *got.AgeSeconds != 0 || got.VerifiedAgeSeconds == nil || *got.VerifiedAgeSeconds != 0 {
			t.Fatalf("first = %+v", got)
		}
		time.Sleep(300 * time.Second)
		for range 63 {
			h.note(bodyMissing)
		}
		if got := h.snapshot(); got.Samples != 64 || got.Verified != 1 || got.Missing != 63 {
			t.Fatalf("full = %+v", got)
		}
		h.note(bodyTimeout)
		time.Sleep(2 * time.Second)
		got := h.snapshot()
		if got.Samples != 64 || got.Missing != 63 || got.Verified != 0 || got.Timeout != 1 ||
			got.Latest != "timeout" || *got.AgeSeconds != 2 || *got.VerifiedAgeSeconds != 302 {
			t.Fatalf("rollover = %+v", got)
		}
	})
}

func TestBodyHistoryParallel(t *testing.T) {
	var h bodyHistory
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			for range 200 {
				h.note([]bodyOutcome{bodyVerified, bodyMissing, bodyTimeout, bodyCanceled, bodyInvalid, bodyUnconfirmed}[i%6])
				got := h.snapshot()
				if got.Samples < 1 || got.Samples > 64 || got.AgeSeconds == nil ||
					got.Samples != got.Verified+got.Missing+got.Timeout+got.Canceled+got.Invalid+got.Unconfirmed {
					t.Errorf("inconsistent read: %+v", got)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestBodyFailure(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bodyOutcome
	}{
		{context.Canceled, bodyCanceled},
		{context.DeadlineExceeded, bodyTimeout},
		{os.ErrDeadlineExceeded, bodyTimeout},
		{&nntppool.AttemptTimeoutError{Phase: nntppool.PhaseResponse}, bodyTimeout},
		{nntppool.ErrCRCMismatch, bodyInvalid},
		{errors.Join(nntppool.ErrArticleUnconfirmed, nntppool.ErrArticleNotFound), bodyUnconfirmed},
		{errors.New("private timeout or missing"), bodyUnconfirmed},
		{nntppool.ErrAuthRejected, bodyUnconfirmed},
	} {
		if got := bodyFailure(tc.err); got != tc.want {
			t.Errorf("%T result = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestBodyHistoryLoopback(t *testing.T) {
	addr, roots, requests := articleServer(t)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.CheckAvailable(t.Context(), []string{"ok@test"}); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Fetch(canceled, "ok@test"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if p.bodies.snapshot().Samples != 0 || requests.Load() != 0 {
		t.Fatal("counted STAT or pre-dispatch cancellation")
	}
	if _, err := p.Fetch(t.Context(), "retry@test"); err == nil {
		t.Fatal("bad CRC accepted")
	}
	if _, err := p.Fetch(t.Context(), "retry@test"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.FetchPlayback(t.Context(), "retry@test"); err != nil {
		t.Fatal(err)
	}
	if got := p.bodies.snapshot(); got.Samples != 2 || got.Verified != 1 || got.Invalid != 1 || requests.Load() != 2 {
		t.Fatalf("incorrect retry or RAM hit count: %+v", got)
	}
	if _, err := p.FetchPlayback(t.Context(), "missing@test"); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := p.transfer(t.Context(), "nocrc@test", nntppool.LaneBackground, MaxArticleBytes); err == nil {
		t.Fatal("missing CRC accepted")
	}
	if _, err := p.Fetch(t.Context(), "invalid@test"); err == nil {
		t.Fatal("bad CRC accepted")
	}
	if _, err := p.FetchPlayback(t.Context(), "size@test"); err == nil {
		t.Fatal("inconsistent span accepted")
	}
	ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	if _, err := p.Fetch(ctx, "stall@test"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	got := p.bodies.snapshot()
	if got.Samples != 7 || got.Verified != 1 || got.Missing != 1 || got.Invalid != 4 || got.Timeout != 1 || got.Latest != "timeout" {
		t.Fatalf("outcomes = %+v", got)
	}
}

func TestBodyHistoryPreemption(t *testing.T) {
	started := make(chan string, 1)
	release := make(chan struct{})
	addr, roots, _ := articleServerWithGate(t, started, release)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	defer close(release)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := make(chan error, 1)
	go func() {
		_, err := p.transfer(ctx, "ok@test", nntppool.LaneBackground, MaxArticleBytes)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no BODY")
	}
	if got := p.bodies.snapshot(); got.Samples != 0 {
		t.Fatal("inflight reported as complete")
	}
	cancel(errWindowPaused)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("transfer did not cancel")
	}
	if got := p.bodies.snapshot(); got.Samples != 1 || got.Canceled != 1 || got.Latest != "canceled" || got.VerifiedAgeSeconds != nil {
		t.Fatalf("preemption = %+v", got)
	}
}
