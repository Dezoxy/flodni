package daemon

import (
	"bytes"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
)

// Without an SSD an ordinary open still starts in warmup. Establish
// sequential proof through Read, stopping before the predictor fires.
func headGapPump(t *testing.T, base, chunk int64) (*fakeEngine, *MkvHandle, *NativePumpState) {
	t.Helper()
	fe, h, ps := gapPump(t)
	raCache.SetPieceLen(h.path, chunk)
	h.usesWarmup = true
	h.state.Store(stateWarmup)
	h.lastOff, h.lastLen, h.requestEnd = -1, 0, 0
	h.seqRun.Store(0)
	h.streamedOnce.Store(false)
	h.openedAt = time.Now()
	app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: h.hash, OpenedAt: h.openedAt,
		ConfirmedAt: h.openedAt, IsHealthy: true})
	ps.pumpOff.Store(base + 14*chunk)
	head := wantPattern(int(3*chunk/4), base)
	raCache.Put(h.path, base, base+int64(len(head))-1, head)
	const step = 128 << 10
	for i := 0; i < len(head); i += step {
		if !bytes.Equal(readBytes(t, h, step, base+int64(i)), head[i:i+step]) {
			t.Fatalf("incorrect head bytes at %d", base+int64(i))
		}
	}
	engineQuiet(t, fe)
	if h.state.Load() != stateWarmup || h.requestEnd != base+int64(len(head)) || h.lastOff <= resumeHeaderLimit ||
		activeStreamingPrimary(h.path, nil) != h || h.seqRun.Load() < primaryProofReads {
		t.Fatal("expected a sequential primary still in warmup")
	}
	// gapPump restores both lookups. A busy bounded lookup must never
	// send this additional speculative work through the blocking path.
	sessionFilePieces = func(string, int, int64, int64) *native.FilePieceMap {
		t.Fatal("blocking lookup during warmup")
		return nil
	}
	headGapAt(base+chunk, chunk)
	return fe, h, ps
}

func headGapAt(target, chunk int64) {
	pumpGapFilePieces = func(_ string, _ int, from, limit int64, _ int) *native.FilePieceMap {
		first := from / chunk
		pm := &native.FilePieceMap{PieceLen: chunk, First: int(first), Complete: make([]bool, (limit-1)/chunk-first+1)}
		for i := range pm.Complete {
			pm.Complete[i] = (first+int64(i))*chunk < target
		}
		return pm
	}
}

func TestPumpGapHeadRepairsAfterBusyLookup(t *testing.T) {
	const chunk = 4 * mb
	fe, h, ps := headGapPump(t, 0, chunk)
	player, end, seq, cursor := h.lastOff, h.requestEnd, h.seqRun.Load(), ps.pumpOff.Load()
	var g pumpGap
	visit := func() bool {
		g.next = time.Time{}
		return g.repair(t.Context(), h, ps, cursor, chunk, player, gapShare(h, chunk))
	}
	lookup := pumpGapFilePieces
	checked := false
	pumpGapFilePieces = func(string, int, int64, int64, int) *native.FilePieceMap {
		checked = true
		return nil
	}
	if visit() || !checked {
		t.Fatal("expected a bounded lookup and no attempt without proof")
	}
	engineQuiet(t, fe)
	pumpGapFilePieces = lookup
	for i := range 2 {
		target := int64(i+1) * chunk
		if !visit() {
			t.Fatalf("no repair at %d", target)
		}
		got := fe.blockCalls()
		if len(got) != i+1 || got[i] != (blockCall{h.hash, h.fileID, target, int(chunk)}) ||
			!bytes.Equal(raCache.Get(h.path, target, target+chunk-1), wantPattern(int(chunk), target)) {
			t.Fatalf("wrong repair at %d, calls=%v", target, got)
		}
	}
	if visit() || len(fe.blockCalls()) != 2 || ps.pumpOff.Load() != cursor || h.state.Load() != stateWarmup ||
		h.lastOff != player || h.requestEnd != end || h.seqRun.Load() != seq {
		t.Fatal("repaired a fourth chunk or changed the reader or pump position")
	}
}

func TestPumpGapHeadEligibility(t *testing.T) {
	const chunk = 4 * mb
	for _, name := range []string{
		"inferred", "restored", "stopped", "wrong source", "disk", "no warmup", "header", "short sequence",
		"pressure", "demand", "waiter", "registry entry removed",
	} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := headGapPump(t, 0, chunk)
			raw, _ := app.playbackRegistry.Load(h.path)
			p := raw.(*PlaybackState)
			switch name {
			case "inferred":
				p.IsHealthy = false
				p.ReadCount, p.LastSeekOff, p.LastReadAt = 24, h.lastOff, time.Now()
				if !h.playbackIsLive() {
					t.Fatal("expected inferred playback")
				}
			case "restored":
				p.ConfirmedAt = h.openedAt.Add(-time.Hour)
			case "stopped":
				p.IsStopped = true
			case "wrong source":
				p.Hash = "other"
			case "disk":
				useDiskWarmup(t)
			case "no warmup":
				h.usesWarmup = false
			case "header":
				h.lastOff = resumeHeaderLimit
				h.requestEnd = h.lastOff + int64(h.lastLen)
			case "short sequence":
				h.seqRun.Store(primaryProofReads - 1)
			case "pressure":
				defer piecePressure.active.Store(piecePressure.active.Swap(true))
			case "demand":
				fetchMetrics.inFlight[demandDirect].Add(1)
				defer fetchMetrics.inFlight[demandDirect].Add(-1)
			case "waiter":
				defer dataSlotWaits.Finish(dataSlotWaits.Start(), nil)
			case "registry entry removed":
				if !h.playbackIsLive() || !h.confirmedHeadRepair(h.hash) {
					t.Fatal("expected live playback with a confirmed head repair")
				}
				app.playbackRegistry.Delete(h.path)
				if h.confirmedHeadRepair(h.hash) {
					t.Fatal("head repair remained eligible after playback removal")
				}
			}
			var g pumpGap
			if g.repair(t.Context(), h, ps, ps.pumpOff.Load(), chunk, h.lastOff, gapShare(h, chunk)) || h.state.Load() != stateWarmup {
				t.Fatal("unexpected head repair or promotion")
			}
			engineQuiet(t, fe)
		})
	}
}

func TestPumpGapHeadBoundary(t *testing.T) {
	for _, tc := range []struct {
		name        string
		base, chunk int64
	}{
		{"at head end", 56 * mb, 4 * mb},
		{"straddles head end", 57 * mb, 3 * mb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe, h, ps := headGapPump(t, tc.base, tc.chunk)
			// The third start is near, but its full chunk would extend past 64 MiB.
			headGapAt(tc.base+2*tc.chunk, tc.chunk)
			var g pumpGap
			if g.repair(t.Context(), h, ps, ps.pumpOff.Load(), tc.chunk, h.lastOff, gapShare(h, tc.chunk)) {
				t.Fatal("repair extended past the head")
			}
			engineQuiet(t, fe)
			// The preceding chunk still fits, including one ending exactly at 64 MiB.
			g.next = time.Time{}
			headGapAt(tc.base+tc.chunk, tc.chunk)
			if !g.repair(t.Context(), h, ps, ps.pumpOff.Load(), tc.chunk, h.lastOff, gapShare(h, tc.chunk)) ||
				!raCache.Covered(h.path, tc.base+tc.chunk, tc.base+2*tc.chunk-1) {
				t.Fatal("lost the last complete chunk in the head")
			}
		})
	}
}

func TestPumpGapHeadRechecksAdmissionAndConfirmation(t *testing.T) {
	const chunk = 4 * mb
	fe, h, ps := headGapPump(t, 0, chunk)
	var g pumpGap
	attempts, deferred := pumpRepairAttempts.Load(), repairStats.demand.Load()
	held := len(masterDataSemaphore)
	// Demand appeared between the first check and the slot reservation.
	fetchMetrics.inFlight[demandAhead].Add(1)
	attempt, published := g.fetch(t.Context(), h, ps, chunk, chunk, h.requestEnd, func() bool { return true })
	fetchMetrics.inFlight[demandAhead].Add(-1)
	if attempt || published || pumpRepairAttempts.Load() != attempts || repairStats.demand.Load() != deferred+1 ||
		len(masterDataSemaphore) != held || !flightFree(h.path, chunk)() {
		t.Fatal("late demand should release capacity without charging an attempt")
	}
	engineQuiet(t, fe)
	// The next visit can try immediately. Inference during I/O no longer
	// suffices to publish even though the same player is still reading.
	publications, unpublished := pumpRepairPublications.Load(), repairStats.unpublished.Load()
	fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
		app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: h.hash,
			ReadCount: 24, LastSeekOff: h.lastOff, LastReadAt: time.Now()})
		fillPattern(p, off)
		return len(p), nil
	}
	if !g.repair(t.Context(), h, ps, ps.pumpOff.Load(), chunk, h.lastOff, gapShare(h, chunk)) ||
		len(fe.blockCalls()) != 1 || !h.playbackIsLive() || raCache.Exists(h.path, chunk) ||
		len(masterDataSemaphore) != held || !flightFree(h.path, chunk)() {
		t.Fatal("expected one discarded repair with all capacity released")
	}
	if pumpRepairAttempts.Load() != attempts+1 || repairStats.unpublished.Load() != unpublished+1 ||
		pumpRepairPublications.Load() != publications {
		t.Fatal("loss of confirmation should count one unpublished attempt")
	}
}
