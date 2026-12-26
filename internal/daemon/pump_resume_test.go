package daemon

import (
	"bytes"
	"flodni/internal/gostorm/native"
	"slices"
	"sync"
	"testing"
	"time"
)

// Hold the pump at the saved position until both handles have read uncached
// bytes. A queued correction can wait for the next chunk decision, but the
// player's demand read must not wait for the previous chunk to arrive.
func TestSlowSwarmResume(t *testing.T) {
	const (
		path  = "/test/slow-resume.mkv"
		chunk = 4 * mb
	)
	for _, tc := range []struct {
		name       string
		target     int64
		interrupts int32
	}{
		{"before saved position", 380 * mb, 0},
		{"after saved position", 420 * mb, 0},
		{"hard seek", 700 * mb, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkResumeOpenCount(t, path)
			sim := newPumpSim(t, path, probeSize, probeAt, 0)
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			corrected := make(chan struct{})
			t.Cleanup(func() { close(corrected) })
			rd := &fakeReader{}
			rd.readFn = func(i int, p []byte, off int64) (int, error) {
				if i == 0 {
					select {
					case <-gate:
					case <-time.After(3 * time.Second):
						t.Error("foreground reads waited for the old pump read")
					}
					if rd.interrupts.Load() != 0 {
						fillPattern(p[:probeStep], off)
						return probeStep, native.ErrInterrupted
					}
				} else if i == 1 {
					// Keep later fills from evicting the prefix we check below.
					<-corrected
				}
				fillPattern(p, off)
				return len(p), nil
			}
			sim.fe.newRead = func() *fakeReader { return rd }
			player := sim.open("player")
			t.Cleanup(player.h.uncountOpen)
			waitUntil(t, "the saved chunk to block", func() bool { return sim.pumpTarget() == probeAt })
			other := sim.open("other")
			t.Cleanup(other.h.uncountOpen)
			player.read(probeSize-chunk, 4096)
			player.read(0, 4096)
			if rd.interrupts.Load() != 0 || sim.pumpState().resumeTarget.Load() != -probeAt {
				t.Fatal("index and header probes disturbed the saved read")
			}

			landing := tc.target + probeStep
			player.read(landing, probeStep)
			other.read(100*mb, probeStep)
			sim.idle()
			if tc.interrupts == 0 && !slices.Contains(sim.demandFetches(), landing) {
				t.Fatal("resume did not exercise a demand miss")
			}
			if got := rd.interrupts.Load(); got != tc.interrupts {
				t.Fatalf("interrupts = %d, want %d", got, tc.interrupts)
			}
			ps := sim.pumpState()
			if got := ps.resumeTarget.Load(); got != landing || sim.primaryOwner() != "[player]" {
				t.Fatalf("queued %d for %s, want %d for player", got, sim.primaryOwner(), landing)
			}
			if sim.pumpTarget() != probeAt || sim.fe.readerCount() != 1 {
				t.Fatal("foreground reads did not use the same blocked pump")
			}

			// A hard seek also prefetches the aligned landing chunk. In
			// that case the pump can skip it and fill the next one.
			next := tc.target
			if raCache.Covered(path, next, next+chunk-1) {
				next += chunk
			}
			release()
			waitUntil(t, "the corrected fill", func() bool { return len(rd.readCalls()) > 1 })
			if got := rd.readCalls()[1].off; got != next || ps.resumeTarget.Load() != 0 || ps.interruptPending.Load() {
				t.Fatalf("next pump read = %d, want %d with correction and interrupt cleared", got, next)
			}
			if got := raCache.Get(path, probeAt, probeAt+probeStep-1); !bytes.Equal(got, wantPattern(probeStep, probeAt)) {
				t.Error("lost the prefix returned by the saved read")
			}
		})
	}
}
