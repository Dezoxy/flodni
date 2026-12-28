package daemon

import (
	"testing"
	"time"
)

func TestNextInterest(t *testing.T) {
	at := time.Unix(1, 0)
	var src nextSource
	a := src.confirm(at, true, true)
	if a == nil {
		t.Fatal("missing initial interest")
	}
	src.confirm(at.Add(time.Second), false, false) // resume
	if src.stop(at, false) != nil || a.stopped {
		t.Fatal("late stop withdrew a newer confirmation")
	}
	if src.stop(at.Add(2*time.Second), false) != a || !a.stopped {
		t.Fatal("stop missed the current play")
	}
	b := src.confirm(at.Add(3*time.Second), true, true)
	if b == a || b.stopped || src.stop(at.Add(2*time.Second), false) != nil {
		t.Fatal("replay borrowed a retired interest")
	}
	src.confirm(at.Add(4*time.Second), false, true)
	if src.stop(at.Add(5*time.Second), false) != nil || b.stopped {
		t.Fatal("ambiguous play lost shared work")
	}
	var overlap nextSource
	held := overlap.confirm(at.Add(time.Second), true, true)
	if !overlap.confirm(at, true, true).stopped || overlap.stop(at.Add(2*time.Second), false) != nil || held.stopped {
		t.Fatal("late competing play displaced a newer source")
	}
	var delayed nextSource
	delayed.stop(at.Add(time.Second), false)
	if !delayed.confirm(at, true, true).stopped {
		t.Fatal("late play survived its stop")
	}
}

func TestNextSharedInterest(t *testing.T) {
	a, b := new(nextInterest), new(nextInterest)
	var h nextHolds
	h.add(a)
	h.add(a)
	h.add(b)
	if h.drop(a) || h.drop(a) || !h.drop(b) {
		t.Fatal("withdrawal requires the last distinct interest")
	}
	for _, unknown := range []bool{false, true} {
		var h nextHolds
		if unknown {
			h.add(nil)
		}
		var many [maxNextInterests + 1]nextInterest
		for i := range many {
			h.add(&many[i])
		}
		for i := range many {
			if h.drop(&many[i]) {
				t.Fatal("overflow or unknown interest allowed withdrawal")
			}
		}
	}
}

func TestNextMultipleHandleStop(t *testing.T) {
	at := time.Unix(1, 0)
	var src nextSource
	a := src.confirm(at, true, true)
	src.stop(at.Add(time.Second), true)
	if src.stop(at.Add(2*time.Second), false) != nil || a.stopped {
		t.Fatal("duplicate stop with fewer handles withdrew an ambiguous play")
	}
	b := src.confirm(at.Add(3*time.Second), true, true)
	src.stop(at.Add(2*time.Second), true)
	if src.stop(at.Add(4*time.Second), false) != b || !b.stopped {
		t.Fatal("older ambiguous stop leaked into replay")
	}
}

func TestNextInterestDelayedStop(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		secondPlay, shared, wantDrop bool
	}{
		{"resume", false, false, true},
		{"another play", true, false, false},
		{"already shared", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Unix(1, 0)
			var src nextSource
			var holds nextHolds
			first := src.confirm(at, true, true)
			first.shared = tc.shared
			holds.add(first)
			src.confirm(at.Add(2*time.Second), false, false)
			if src.stop(at.Add(time.Second), false) != nil || first.stopped {
				t.Fatal("late stop withdrew the resumed play")
			}
			// Playback applied that late stop and reports a new start.
			holds.add(src.confirm(at.Add(3*time.Second), true, tc.secondPlay))
			if len(holds.owners) != 1 {
				t.Error("a live interest was orphaned")
			}
			last := src.stop(at.Add(4*time.Second), false)
			if holds.drop(last) != tc.wantDrop || first.stopped != tc.wantDrop {
				t.Fatal("final stop did not respect remaining interest")
			}
		})
	}
}
