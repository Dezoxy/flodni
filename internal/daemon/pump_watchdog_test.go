package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"flodni/internal/promtext"
)

func gaugeBody(t *testing.T) string {
	t.Helper()
	var w promtext.Writer
	collectPumpWatchdogProm(&w)
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	return string(w.Bytes())
}

// A pump that is gone while the player plays (here it is cancelled; the handle the player
// reads through attached to it and still believes it has a pump) is noticed by the gauge at
// once and replaced by the watchdog once it has been missing for the grace period.
func TestTheWatchdogRestartsAPumpThatWentMissingDuringPlayback(t *testing.T) {
	const path = "/test/watchdog.mkv"
	sim := newPumpSim(t, path, eofSize, eofAt, probeFetch)
	buf := captureLog()
	a := sim.open("A")
	b := sim.open("B") // attaches to A's pump
	sim.settle()
	a.release()
	b.readRange(eofAt, 40*probeStep, probeStep)
	p := sim.open("P")
	p.readRange(0, 1*mb, probeStep)
	sim.settle()
	if body := gaugeBody(t); !strings.Contains(body, "flodni_playing_sessions_without_pump 0\n") {
		t.Fatalf("gauge with a pump:\n%s", body)
	}

	sim.endPump()
	if body := gaugeBody(t); !strings.Contains(body, "flodni_playing_sessions_without_pump 1\n") {
		t.Fatalf("gauge without a pump:\n%s", body)
	}
	restarts := pumpWatchdogRestarts.Load()
	w := newPumpWatchdog()
	t0 := time.Now()
	w.tick(t0)
	w.tick(t0.Add(pumpWatchdogGrace - time.Second))
	if pumpRegistered(path) {
		t.Fatal("the watchdog restarted the pump before the grace period")
	}
	w.tick(t0.Add(pumpWatchdogGrace))
	if !pumpRegistered(path) {
		t.Fatal("no pump after the grace period")
	}
	if got := pumpWatchdogRestarts.Load() - restarts; got != 1 {
		t.Errorf("restarts counted = %d, want 1", got)
	}
	if !strings.Contains(buf.String(), "[Pump] watchdog: no pump for watchdog.mkv during playback for 10s; restarting") {
		t.Errorf("no watchdog line in:\n%s", buf.String())
	}

	next := eofAt + 40*probeStep
	b.readRange(next, 8*probeStep, probeStep)
	pumpFollows(t, sim, next)
	if body := gaugeBody(t); !strings.Contains(body, "flodni_playing_sessions_without_pump 0\n") {
		t.Errorf("gauge after the restart:\n%s", body)
	}
	if got := sim.primaryOwner(); got != "[B]" {
		t.Errorf("primary owner = %s, want [B]", got)
	}
	if got, want := sim.resumeOff(), next+7*probeStep; got != want {
		t.Errorf("resume position = %d MiB, want %d MiB", got/mb, want/mb)
	}
}

// A file with no playback, or a playback with no handle, is not a session without a pump.
func TestAFileNobodyPlaysIsNotASessionWithoutAPump(t *testing.T) {
	sim := newPumpSim(t, "/test/watchdog-idle.mkv", eofSize, eofAt, 0)
	a := sim.open("A")
	sim.settle()
	a.release()
	sim.endPump()
	if body := gaugeBody(t); !strings.Contains(body, "flodni_playing_sessions_without_pump 0\n") {
		t.Errorf("gauge with no handle open:\n%s", body)
	}
}

// An ordinary play can arrive after Open and the first read. Let the
// predictor win every race so no subsequent miss can upgrade the handle.
func TestWatchdogFirstFillAfterLatePlay(t *testing.T) {
	for _, budget := range []int64{2 * gb, 3 * gb} {
		t.Run(fmt.Sprintf("%dGiB", budget/gb), func(t *testing.T) {
			const path = "/test/late-play.mkv"
			s := newPumpSim(t, path, 2304*mb+1, 0, 0)
			cfg := *gc()
			cfg.PumpOnOpen, cfg.ReadAheadBudget = false, budget
			globalConfig.Store(&cfg)
			h := engineHandle(path, s.size)
			h.hasSlot.Store(false)
			h.openedAt, h.usesWarmup = time.Now(), true
			h.state.Store(stateWarmup)
			ps := &PlaybackState{Path: path, Hash: h.hash, OpenedAt: h.openedAt}
			app.playbackRegistry.Store(path, ps)
			storeOpenHandle(h)
			a := &simHandle{name: "A", h: h, sim: s}
			s.handles = append(s.handles, a)
			raCache.Put(path, 0, 4*mb-1, wantPattern(int(4*mb), 0))
			a.read(0, int(mb))
			if !ps.confirmWebhook(time.Now(), true, false) {
				t.Fatal("late play did not start a session")
			}
			for off := mb; off <= 17*mb; off += mb {
				if !raCache.Covered(path, off, off+mb-1) {
					t.Fatalf("prediction did not cover %d", off)
				}
				a.read(off, int(mb))
				s.idle()
			}
			if !h.isPrimaryHandle.Load() || len(s.fe.blockCalls()) == 0 || s.fe.readerCount() != 0 {
				t.Fatal("expected a sequential primary served by predictions without a pump")
			}
			if playingWithoutPump()[path] != h {
				t.Fatal("watchdog omitted a confirmed primary that never acquired a pump")
			}
			w, now := newPumpWatchdog(), time.Now()
			w.tick(now)
			w.tick(now.Add(pumpWatchdogGrace - time.Nanosecond))
			if s.fe.readerCount() != 0 {
				t.Fatal("first fill skipped the grace period")
			}
			w.tick(now.Add(pumpWatchdogGrace))
			if s.fe.readerCount() != 1 {
				t.Fatal("first fill missing after grace")
			}
			waitUntil(t, "first pump read", func() bool { return len(s.pumpReads()) != 0 })
			s.endPump()
			if budget == 3*gb && playingWithoutPump()[path] != nil {
				t.Fatal("a cancelled pump was treated as never started")
			}
		})
	}
}

func firstFillReader(t *testing.T, s *pumpSim) *MkvHandle {
	t.Helper()
	h := engineHandle(s.path, s.size)
	h.hasSlot.Store(false)
	h.openedAt = s.playback().ConfirmedAt.Add(-time.Second)
	h.lastActivityTime = time.Now()
	h.lastRead.Store(h.lastActivityTime.UnixNano())
	h.lastOff = 20 * mb
	h.isPrimaryHandle.Store(true)
	h.streamedOnce.Store(true)
	h.seqRun.Store(secondaryProof)
	h.sequentialBytes.Store(secondaryBytes)
	storeOpenHandle(h)
	s.handles = append(s.handles, &simHandle{h: h, sim: s})
	return h
}

func firstFillSim(t *testing.T, size int64) *pumpSim {
	t.Helper()
	s := newPumpSim(t, "/test/first-fill.mkv", size, 0, 0)
	cfg := *gc()
	cfg.PumpOnOpen, cfg.ReadAheadBudget, cfg.FillPaceMarginMB = false, 3*gb, 16
	globalConfig.Store(&cfg)
	return s
}

func TestWatchdogFirstFillEligibility(t *testing.T) {
	for _, name := range []string{
		"inferred", "stopped", "removed", "restored", "wrong hash", "retired source",
		"released", "refused", "probe", "short run", "little progress", "paused", "tail probe",
		"nearly done", "resident", "covered margin", "cold probe", "cold asleep", "cold live",
	} {
		t.Run(name, func(t *testing.T) {
			s := firstFillSim(t, 96*mb)
			h, ps := firstFillReader(t, s), s.playback()
			switch name {
			case "inferred":
				ps.IsHealthy = false
				ps.ReadCount, ps.LastSeekOff, ps.LastReadAt = 30, h.lastOff, time.Now()
			case "stopped":
				ps.IsStopped = true
			case "removed":
				ps.removed.Store(true)
			case "restored":
				ps.ConfirmedAt = h.openedAt.Add(-time.Hour)
			case "wrong hash":
				ps.Hash = "other"
			case "retired source":
				h.ram = raCache.OpenSource(h.path, h.hash, h.fileID, h.size)
				defer h.ram.Release()
				other := raCache.OpenSource(h.path, h.hash, h.fileID+1, h.size)
				defer other.Release()
				if !h.ram.Bind(h.hash, h.fileID, h.size) || !other.Bind(h.hash, h.fileID+1, h.size) || !h.ram.Stale() {
					t.Fatal("duplicate path did not retire the old generation")
				}
			case "released":
				h.released.Store(true)
			case "refused":
				h.wakeRefused.Store(true)
			case "probe":
				h.isPrimaryHandle.Store(false)
			case "short run":
				h.seqRun.Store(secondaryProof - 1)
			case "little progress":
				h.sequentialBytes.Store(secondaryBytes - 1)
			case "paused":
				h.lastRead.Store(time.Now().Add(-2 * primaryActiveWindow()).UnixNano())
			case "tail probe":
				h.tailHold.Store(h.lastOff)
			case "nearly done":
				h.lastOff = h.size - 2*mb
			case "resident", "covered margin":
				end := h.size
				if name == "covered margin" {
					end = h.lastOff + 16*mb
				}
				buf := make([]byte, 4*mb)
				for off := h.lastOff; off < end; off += 4 * mb {
					raCache.Put(h.path, off, off+4*mb-1, buf)
				}
			case "cold probe", "cold asleep", "cold live":
				prev := torrentLive
				defer func() { torrentLive = prev }()
				torrentLive = func(string) bool { return name != "cold asleep" }
				h.cold = &coldScan{}
				h.cold.resolved.Store(name != "cold probe")
			}
			if got, want := playingWithoutPump()[h.path] == h, name == "cold live"; got != want {
				t.Fatalf("first fill eligible = %t, want %t", got, want)
			}
		})
	}
}

func TestWatchdogFirstFillHandoffAndSlotRetry(t *testing.T) {
	s := firstFillSim(t, 256*mb)
	h := firstFillReader(t, s)
	w, now := newPumpWatchdog(), time.Now()
	w.tick(now)
	h.isPrimaryHandle.Store(false)
	next := firstFillReader(t, s)
	w.tick(now.Add(pumpWatchdogGrace))
	if s.fe.readerCount() != 0 {
		t.Fatal("successor inherited the old primary's grace")
	}
	for len(masterDataSemaphore) < cap(masterDataSemaphore) {
		masterDataSemaphore <- struct{}{}
	}
	w.tick(now.Add(2 * pumpWatchdogGrace))
	for len(masterDataSemaphore) > 0 {
		<-masterDataSemaphore
	}
	w.tick(now.Add(3*pumpWatchdogGrace - time.Nanosecond))
	if s.fe.readerCount() != 0 {
		t.Fatal("slot refusal did not restart grace")
	}
	w.tick(now.Add(3 * pumpWatchdogGrace))
	if s.fe.readerCount() != 1 || !next.hasSlot.Load() || h.hasSlot.Load() {
		t.Fatal("successor did not acquire the available slot")
	}
	if !h.attachToExistingPump(s.pumpState()) {
		t.Fatal("original handle did not attach")
	}
	s.endPump()
	h.dropOrphanedPumpRef()
	becomePrimary(h, promoteSequentialReads, h.lastOff, secondaryProof)
	if playingWithoutPump()[h.path] != nil {
		t.Fatal("dropped attachment was treated as never having a pump")
	}
}

func TestWatchdogFirstFillAdaptiveEOF(t *testing.T) {
	s := firstFillSim(t, 97*mb)
	h := firstFillReader(t, s)
	raCache.SetPieceLen(h.path, 3*mb)
	w, now := newPumpWatchdog(), time.Now()
	w.tick(now)
	w.tick(now.Add(pumpWatchdogGrace))
	if s.fe.readerCount() != 1 {
		t.Fatal("no first pump")
	}
	waitUntil(t, "adaptive pump to reach EOF", s.pumpGone)
	if raCache.ChunkSize(h.path) != 3*mb || !raCache.Covered(h.path, h.size-1, h.size-1) {
		t.Fatal("pump did not reach a genuine EOF")
	}
	raCache.Drop(h.path, 24*mb, 27*mb)
	for i := 2; i <= 4; i++ {
		w.tick(now.Add(time.Duration(i) * pumpWatchdogGrace))
	}
	if s.fe.readerCount() != 1 || playingWithoutPump()[h.path] != nil {
		t.Fatal("eviction at a genuine EOF triggered a repeated start")
	}
}

// A reader can be created while the observed playback is ending. The
// failed publication must give its slot back without claiming a start.
func TestWatchdogFirstFillRechecksPublication(t *testing.T) {
	for _, name := range []string{"stop", "handoff", "removed", "replay", "seek", "released"} {
		t.Run(name, func(t *testing.T) {
			s := firstFillSim(t, 96*mb)
			h, ps := firstFillReader(t, s), s.playback()
			rd := &fakeReader{}
			s.fe.newRead = func() *fakeReader {
				switch name {
				case "stop":
					ps.mu.Lock()
					ps.IsHealthy, ps.IsStopped = false, true
					ps.mu.Unlock()
				case "handoff":
					h.isPrimaryHandle.Store(false)
				case "removed":
					app.playbackRegistry.Delete(h.path)
				case "replay":
					s.play()
				case "seek":
					h.seqRun.Store(0)
				case "released":
					h.released.Store(true)
				}
				return rd
			}
			w, now := newPumpWatchdog(), time.Now()
			w.tick(now)
			w.tick(now.Add(pumpWatchdogGrace))
			if rd.closes.Load() != 1 || h.hasSlot.Load() || pumpRegistered(h.path) || len(masterDataSemaphore) != 0 {
				t.Fatal("late pump published or leaked its reader or slot")
			}
		})
	}
}

// Another file starting or finishing can move a path across the EOF
// boundary even when the new primary is at exactly the old position.
func TestWatchdogFirstFillGraceTransition(t *testing.T) {
	for _, name := range []string{"lead shrinks", "lead grows"} {
		t.Run(name, func(t *testing.T) {
			const other = "/test/other-pump.mkv"
			s := firstFillSim(t, 2*gb)
			h := firstFillReader(t, s)
			if name == "lead grows" {
				registerPump(t, other, true)
			}
			w, now := newPumpWatchdog(), time.Now()
			w.tick(now)
			h.isPrimaryHandle.Store(false)
			next := firstFillReader(t, s)
			if name == "lead shrinks" {
				registerPump(t, other, true)
			} else {
				app.activePumps.Delete(other)
			}
			w.tick(now.Add(pumpWatchdogGrace))
			if s.fe.readerCount() != 0 {
				t.Fatal("successor inherited grace across the EOF boundary")
			}
			w.tick(now.Add(2 * pumpWatchdogGrace))
			if s.fe.readerCount() != 1 || !next.hasSlot.Load() {
				t.Fatal("successor did not start after its own grace")
			}
		})
	}
}

// A resume updates confirmation without moving SessionStart. A healthy
// refresh should preserve grace, but a final stop must end it.
func TestWatchdogFirstFillResume(t *testing.T) {
	for _, name := range []string{"stopped during grace", "stopped during creation", "healthy refresh"} {
		t.Run(name, func(t *testing.T) {
			s := firstFillSim(t, 96*mb)
			h, ps := firstFillReader(t, s), s.playback()
			resume := func() {
				stop := name != "healthy refresh"
				if stop && ps.stopWebhook(h.path).IsZero() {
					t.Fatal("stop did not end playback")
				}
				started, accepted := ps.confirmSource(time.Now(), false, false, 0, 0)
				if !accepted || started != stop {
					t.Fatalf("resume started=%t accepted=%t", started, accepted)
				}
			}
			w, now := newPumpWatchdog(), time.Now()
			w.tick(now)
			if name == "stopped during creation" {
				s.fe.newRead = func() *fakeReader {
					resume()
					return &fakeReader{}
				}
			} else {
				resume()
			}
			w.tick(now.Add(pumpWatchdogGrace))
			if name == "healthy refresh" {
				if !h.hasSlot.Load() {
					t.Fatal("refresh reset the same playback's grace")
				}
				return
			}
			if h.hasSlot.Load() || pumpRegistered(h.path) || len(masterDataSemaphore) != 0 {
				t.Fatal("resume inherited a stopped session's pump admission")
			}
			s.fe.newRead = nil
			w.tick(now.Add(2 * pumpWatchdogGrace))
			w.tick(now.Add(3 * pumpWatchdogGrace))
			if !h.hasSlot.Load() {
				t.Fatal("fresh resume failed to qualify after its own grace")
			}
		})
	}
}

func TestWatchdogFirstFillColdGap(t *testing.T) {
	s := firstFillSim(t, 96*mb)
	h := firstFillReader(t, s)
	h.cold = &coldScan{}
	h.cold.resolved.Store(true)
	h.lastOff = 21 * mb
	before := torrentLive
	torrentLive = func(string) bool { return true }
	t.Cleanup(func() { torrentLive = before })
	raCache.Put(h.path, 20*mb, 24*mb-1, make([]byte, 4*mb))
	raCache.Put(h.path, 28*mb, 29*mb-1, make([]byte, mb))
	w, now := newPumpWatchdog(), time.Now()
	w.tick(now)
	w.tick(now.Add(pumpWatchdogGrace))
	waitUntil(t, "cold pump to reach EOF", s.pumpGone)
	if !raCache.Covered(h.path, h.size-1, h.size-1) || !raCache.Covered(h.path, 24*mb, 28*mb-1) {
		t.Fatalf("cold first fill skipped the near gap, reads=%v", s.pumpReads())
	}
}

func TestWatchdogFirstFillCountsOnlyOwnPublication(t *testing.T) {
	s := firstFillSim(t, 96*mb)
	h := firstFillReader(t, s)
	w, now := newPumpWatchdog(), time.Now()
	w.tick(now)
	before := pumpWatchdogRestarts.Load()
	buf := captureLog()
	// Hold the creation lock until the watchdog has seen the gap.
	// An ordinary starter wins publication before the watchdog proceeds.
	func() {
		pumpCreationMu.Lock()
		done := make(chan struct{})
		defer func() {
			pumpCreationMu.Unlock()
			<-done
		}()
		go func() {
			defer close(done)
			w.tick(now.Add(pumpWatchdogGrace))
		}()
		waitUntil(t, "watchdog attempt", func() bool {
			return strings.Contains(buf.String(), "[Pump] watchdog: no pump")
		})
		registerPump(t, h.path, false)
	}()
	if pumpWatchdogRestarts.Load() != before || s.fe.readerCount() != 0 {
		t.Fatal("watchdog claimed another starter's pump")
	}
}
