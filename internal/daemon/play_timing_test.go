package daemon

import (
	"testing"
	"time"
)

func TestPlayTimingTerminalProgress(t *testing.T) {
	const ms = int64(time.Millisecond)
	var s playTimeline
	s.delivery(1, ms, 1<<20, false, false)
	s.failure(2, 2*ms)
	s.delivery(3, 5*ms, 1<<20, false, false)
	s.failure(4, 6*ms)
	s.delivery(5, 6*ms, 64<<10, true, false)
	got := s.relative(ms, true)
	if got == nil || got.FirstMS != 1 || got.LastMS != 5 || got.Phase != "early" || got.RecoveryMS != nil {
		t.Fatalf("probe or progress before last failure treated as recovery: %+v", got)
	}
	s.delivery(6, 8*ms, 1, true, false)
	s.delivery(7, 9*ms, 1<<20, false, false)
	if r := s.relative(ms, true).RecoveryMS; r == nil || *r != 2 {
		t.Fatalf("first qualifying recovery = %v", r)
	}
	if s.relative(ms, false).RecoveryMS != nil {
		t.Fatal("non-served play has recovery")
	}
}

func TestPlayTimingPhase(t *testing.T) {
	const sec = int64(time.Second)
	for _, tc := range []struct {
		jump, failure int64
		want          string
	}{
		{0, 0, "early"}, {0, 15 * sec, "early"}, {0, 15*sec + 1, "playback"},
		{sec, 2 * sec, "after_seek"}, {sec, 16 * sec, "after_seek"}, {sec, 16*sec + 1, "playback"},
	} {
		var s playTimeline
		s.delivery(1, sec+tc.jump, 1<<20, false, tc.jump > 0)
		s.failure(2, sec+tc.failure)
		got := s.relative(sec, false)
		if got == nil || got.Phase != tc.want || got.FirstMS != got.LastMS {
			t.Fatalf("jump %d, failure %d: %+v", tc.jump, tc.failure, got)
		}
	}
}

func TestPlayTimingReopen(t *testing.T) {
	const ms = int64(time.Millisecond)
	for _, reverse := range []bool{false, true} {
		var a, b playTimeline
		a.failure(1, ms)
		b.delivery(2, 3*ms, 1<<20-1, false, false)
		b.delivery(3, 4*ms, 1, false, false)
		if reverse {
			a, b = b, a
		}
		a.merge(b)
		got := a.relative(ms, true)
		if got == nil || got.RecoveryMS == nil || *got.RecoveryMS != 3 {
			t.Fatalf("wrong recovery after reopen: %+v", got)
		}
	}
}

func TestPlayTimingUncertainEvidence(t *testing.T) {
	for _, tc := range []struct {
		order uint64
		at    int64
	}{{1, 4}, {3, 2}} {
		var s playTimeline
		s.failure(2, 3)
		s.delivery(tc.order, tc.at, 1<<20, false, false)
		if s.relative(1, true) != nil {
			t.Fatal("out-of-order sample accepted")
		}
	}
	var a, b playTimeline
	a.failure(1, 1)
	b.failure(2, 2)
	a.failure(3, 3)
	a.merge(b)
	if a.relative(1, false) != nil {
		t.Fatal("overlapping summaries guessed a result")
	}
}

func TestPlayTimingNoConfirmedProgress(t *testing.T) {
	var a playTimeline
	a.failure(1, int64(21*time.Second))
	if got := a.relative(1, false); got == nil || got.Phase != "unknown" {
		t.Fatalf("no qualifying body before delayed failure: %+v", got)
	}
	a.delivery(2, int64(22*time.Second), 64<<10, true, false)
	var b playTimeline
	b.delivery(3, int64(23*time.Second), 1<<20, false, false)
	a.merge(b)
	if got := a.relative(1, true); got == nil || got.RecoveryMS != nil {
		t.Fatalf("partial intervals cannot establish exact recovery: %+v", got)
	}
}

func TestPlayTimingClock(t *testing.T) {
	for _, start := range []time.Time{time.Now(), time.Unix(1, 0)} {
		before := playTimingAt(start)
		after := playTimingAt(start.Add(20 * time.Second))
		if before <= 0 || after-before != int64(20*time.Second) {
			t.Fatalf("clock %v: elapsed %d", start, after-before)
		}
		var s playTimeline
		s.failure(1, before)
		if got := s.relative(after, false); got != nil {
			t.Fatalf("failure before open: %+v", got)
		}
	}
}
