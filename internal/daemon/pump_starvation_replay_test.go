package daemon

import (
	"testing"
	"time"
)

const replayMiB = 1 << 20

// A zero horizon selects the current sixteen-visit model.
var replayHorizons = [...]time.Duration{0, 10 * time.Second, 15 * time.Second}

func TestStarvationReplayCadence(t *testing.T) {
	const (
		ms     = time.Millisecond
		almost = 600*ms - time.Nanosecond
		nine   = 9 * time.Second
		never  = 0
	)
	for _, tc := range []struct {
		name                  string
		gaps                  []time.Duration
		current, ten, fifteen time.Duration
	}{
		{"100ms", []time.Duration{100 * ms}, never, nine, nine},
		{"500ms", []time.Duration{500 * ms}, never, nine, nine},
		{"600ms-1ns", []time.Duration{almost}, never, 16 * almost, 16 * almost},
		{"600ms", []time.Duration{600 * ms}, nine, nine, nine},
		{"1s", []time.Duration{time.Second}, nine, nine, nine},
		{"jitter", []time.Duration{100 * ms, 400 * ms, 300 * ms, 700 * ms}, never, nine, nine},
		{"sparse", []time.Duration{4 * time.Second}, 12 * time.Second, never, 12 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, horizon := range replayHorizons {
				want := [...]time.Duration{tc.current, tc.ten, tc.fifteen}[i]
				r := starvationReplay{horizon: horizon}
				var first, elapsed time.Duration
				for visit := 0; elapsed <= 15*time.Second; visit++ {
					if r.visit(crawlingPump(elapsed)) {
						first = elapsed
						break
					}
					elapsed += tc.gaps[visit%len(tc.gaps)]
				}
				if first != want {
					t.Errorf("horizon=%v first revival at %v, want %v (zero means none)", horizon, first, want)
				}
			}
		})
	}
}

func TestStarvationReplayWindowBoundary(t *testing.T) {
	for _, horizon := range replayHorizons {
		r := starvationReplay{horizon: horizon}
		r.visit(crawlingPump(0))
		if r.visit(crawlingPump(9*time.Second-time.Nanosecond)) || !r.visit(crawlingPump(9*time.Second)) {
			t.Errorf("horizon=%v did not evaluate at exactly nine seconds", horizon)
		}
	}
}

func TestStarvationReplayGuards(t *testing.T) {
	for _, horizon := range replayHorizons {
		for _, tc := range []struct {
			name                        string
			initialPlayer, pump, player int64
			inactive, pending, want     bool
		}{
			{"no playback", 52, 64 * replayMiB, 61 * replayMiB, true, false, false},
			{"no progress", 52, 64 * replayMiB, 52 * replayMiB, false, false, false},
			{"backwards", 52, 64 * replayMiB, 51 * replayMiB, false, false, false},
			{"lead at limit", 44, 64 * replayMiB, 48 * replayMiB, false, false, false},
			{"thin lead", 44, 64 * replayMiB, 48*replayMiB + 1, false, false, true},
			{"healthy 75 percent", 52, 70 * replayMiB, 60 * replayMiB, false, false, false},
			{"below 75 percent", 52, 70*replayMiB - 1, 60 * replayMiB, false, false, true},
			{"interrupt pending", 52, 64 * replayMiB, 61 * replayMiB, false, true, false},
		} {
			r := starvationReplay{horizon: horizon}
			start := crawlingPump(0)
			start.playerOff = tc.initialPlayer * replayMiB
			r.visit(start)
			v := crawlingPump(9 * time.Second)
			v.offset, v.playerOff = tc.pump, tc.player
			v.inactive, v.pending = tc.inactive, tc.pending
			if got := r.visit(v); got != tc.want {
				t.Errorf("%s horizon=%v fired=%t, want %t", tc.name, horizon, got, tc.want)
			}
			if tc.pending && !r.visit(crawlingPump(10*time.Second)) {
				t.Errorf("horizon=%v pending interrupt consumed the window or cooldown", horizon)
			}
		}
	}
}

func TestStarvationReplayParksAndSeek(t *testing.T) {
	for _, horizon := range replayHorizons {
		for _, tc := range []struct {
			name                  string
			corrected, budgetPark bool
			want                  int
		}{
			{"lead park", false, false, 9},
			{"seek jump", true, false, 18},
			{"budget park", false, true, 19},
		} {
			r := starvationReplay{horizon: horizon}
			for sec := 0; sec <= tc.want; sec++ {
				v := crawlingPump(time.Duration(sec) * time.Second)
				// Start outside the hard limit. This park happens after sampling.
				if sec == 0 && chunkWithinLead(v.offset, v.playerOff, pumpLeadLimit(16*replayMiB, 4*replayMiB)) {
					t.Fatal("fixture did not start parked")
				}
				if sec == 9 {
					v.corrected, v.budgetPark = tc.corrected, tc.budgetPark
				}
				if tc.corrected && sec >= 9 {
					// Post-jump cursor aligned to the new player chunk.
					v.offset = 512 * replayMiB
					v.playerOff = v.offset + int64(sec-9)*replayMiB
				}
				if got := r.visit(v); got != (sec == tc.want) {
					t.Fatalf("%s horizon=%v at %ds fired=%t, want first at %ds", tc.name, horizon, sec, got, tc.want)
				}
				if sec == 9 && ((tc.corrected && len(r.samples) != 1) || (tc.budgetPark && len(r.samples) != 0)) {
					t.Fatalf("%s horizon=%v retained %d samples", tc.name, horizon, len(r.samples))
				}
			}
		}
	}
}

func TestStarvationReplayCooldownAndBound(t *testing.T) {
	for i, horizon := range replayHorizons {
		r := starvationReplay{horizon: horizon}
		maxSamples := [...]int{16, 11, 16}[i]
		for sec := 0; sec <= 69; sec++ {
			got := r.visit(crawlingPump(time.Duration(sec) * time.Second))
			if got != (sec == 9 || sec == 69) || (got && len(r.samples) != 0) {
				t.Fatalf("horizon=%v at %ds fired=%t retained=%d", horizon, sec, got, len(r.samples))
			}
		}
		for i := 0; i <= 1200; i++ {
			v := crawlingPump(70*time.Second + time.Duration(i)*100*time.Millisecond)
			v.inactive = true
			if r.visit(v) || len(r.samples) > maxSamples || (i == 1200 && len(r.samples) != maxSamples) {
				t.Fatalf("horizon=%v at visit %d retained=%d", horizon, i, len(r.samples))
			}
		}
	}
}

func TestStarvationReplayBlockedFetch(t *testing.T) {
	for _, tc := range []struct {
		blocked      time.Duration
		ten, fifteen bool
	}{
		{10 * time.Second, true, true},
		{10*time.Second + time.Nanosecond, false, true},
		{12 * time.Second, false, true},
		{15 * time.Second, false, true},
		{15*time.Second + time.Nanosecond, false, false},
	} {
		for i, horizon := range replayHorizons {
			r := starvationReplay{horizon: horizon}
			r.visit(crawlingPump(0))
			// A blocked read allows no visits. An expired window needs
			// nine new seconds. Otherwise the cooldown applies by then.
			want := [...]bool{true, tc.ten, tc.fifteen}[i]
			if got := r.visit(crawlingPump(tc.blocked)); got != want {
				t.Errorf("horizon=%v return at %v fired=%t, want %t", horizon, tc.blocked, got, want)
			}
			if got := r.visit(crawlingPump(tc.blocked + 9*time.Second)); got == want {
				t.Errorf("horizon=%v nine seconds after %v fired=%t", horizon, tc.blocked, got)
			}
		}
	}
}

// A visit models one pass through nativePump's sampling site. Feed it
// post-correction offsets, budget decisions and pending interrupts directly.
// Neither scheduling nor the effects of an actual interrupt are simulated.
type starvationVisit struct {
	watchSample
	corrected, budgetPark, inactive, pending bool
}

func crawlingPump(elapsed time.Duration) starvationVisit {
	return starvationVisit{watchSample: watchSample{
		t:         time.Unix(0, 0).Add(elapsed),
		offset:    64 * replayMiB,
		playerOff: 52*replayMiB + int64(elapsed)*replayMiB/int64(time.Second),
	}}
}

type starvationReplay struct {
	horizon     time.Duration
	samples     []watchSample
	lastRevival time.Time
}

func (r *starvationReplay) visit(v starvationVisit) bool {
	if v.corrected || v.budgetPark {
		r.samples = r.samples[:0]
	}
	if v.budgetPark {
		return false
	}
	if r.horizon > 0 {
		// Keep anchors at least one second apart, up to 11 or 16. Evaluate
		// against the current visit even when it is too soon to retain it.
		for len(r.samples) > 0 && v.t.Sub(r.samples[0].t) > r.horizon {
			r.samples = r.samples[1:]
		}
		if len(r.samples) == 0 || v.t.Sub(r.samples[len(r.samples)-1].t) >= time.Second {
			r.samples = append(r.samples, v.watchSample)
		}
	} else {
		// Model nativePump's current window of sixteen consecutive visits.
		r.samples = append(r.samples, v.watchSample)
		if len(r.samples) > 16 {
			r.samples = r.samples[len(r.samples)-16:]
		}
	}
	first := r.samples[0]
	seconds := v.t.Sub(first.t).Seconds()
	if seconds < 9 {
		return false
	}
	pumpRate := float64(v.offset-first.offset) / seconds
	playerRate := float64(v.playerOff-first.playerOff) / seconds
	if !shouldFireStarvationRevival(!v.inactive, v.offset-v.playerOff, pumpRate, playerRate, v.t.Sub(r.lastRevival)) || v.pending {
		return false
	}
	r.lastRevival = v.t
	r.samples = r.samples[:0]
	return true
}
