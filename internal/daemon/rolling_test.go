package daemon

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/rolling"
)

// Single-range stand-in for the disk worker. The store's own tests exercise
// actual payload I/O, corruption handling and reservations.
type rollingFixture struct {
	key                      rolling.Key
	start, end, trimmed      int64
	offers, reads, forgotten int
	fail                     bool
	onRead                   func()
}

func (f *rollingFixture) Offer(k rolling.Key, start, end int64) {
	f.offers++
	f.key, f.start, f.end = k, start, end
}

func (f *rollingFixture) CoveredRun(k rolling.Key, off, limit int64) int64 {
	if k != f.key || off < f.start || off >= f.end {
		return 0
	}
	return min(f.end, limit) - off
}

func (f *rollingFixture) ReadAt(k rolling.Key, off int64, dst []byte) bool {
	f.reads++
	if f.onRead != nil {
		f.onRead()
	}
	for i := range dst {
		dst[i] = 0xff // even a failed copy can leave a dirty prefix
	}
	return !f.fail && f.CoveredRun(k, off, off+int64(len(dst))) == int64(len(dst))
}

func (f *rollingFixture) Forget(k rolling.Key) {
	if k == f.key {
		f.forgotten++
		f.end = f.start
	}
}

func (f *rollingFixture) Trim(k rolling.Key, before int64) {
	if k == f.key {
		f.trimmed = before
	}
}

func (f *rollingFixture) Bytes(k rolling.Key) int64 {
	if k == f.key {
		return f.end - f.start
	}
	return 0
}

func (f *rollingFixture) Stats() rolling.Stats { return rolling.Stats{UsedBytes: f.end - f.start} }

func installRollingFixture(t *testing.T, h *MkvHandle) *rollingFixture {
	t.Helper()
	h.ram = raCache.OpenSource(h.path, h.hash, h.fileID, h.size)
	if !h.ram.Bind(h.hash, h.fileID, h.size) {
		t.Fatal("bind")
	}
	h.openHash = h.hash
	h.lastRead.Store(time.Now().UnixNano())
	h.isPrimaryHandle.Store(true)
	h.streamedOnce.Store(true)
	h.seqRun.Store(primaryProofReads)
	h.state.Store(stateStreaming)
	app.activeHandles.Store(h, true)
	app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: h.hash, IsHealthy: true})
	f := &rollingFixture{}
	old := activeRolling.Swap(newRollingCache(f))
	t.Cleanup(func() {
		activeRolling.Store(old)
		h.ram.Release()
		if v, ok := app.priorityTimers.LoadAndDelete(h.path); ok {
			v.(*time.Timer).Stop()
		}
	})
	return f
}

func rollingPlayback(t *testing.T) (*fakeEngine, *MkvHandle, *rollingFixture) {
	t.Helper()
	fe := useEngineReadPath(t)
	resetSessionState(t)
	h := engineHandle("/test/rolling.mkv", 3*gb)
	h.lastOff = gapStart
	return fe, h, installRollingFixture(t, h)
}

func TestRollingAdmissionAndRetirement(t *testing.T) {
	fe, h, f := rollingPlayback(t)
	gen := h.ram.Generation()
	rollingDisplaced(h.path, gen, 0, gapStart)
	rollingDisplaced(h.path, gen+1, gapStart, gapStart+mb)
	rollingDisplaced(h.path, gen, h.size, h.size+1)
	if f.offers != 0 {
		t.Fatal("offered consumed or unrelated bytes")
	}
	h.mu.Lock()
	rollingDisplaced(h.path, gen, gapStart-1, gapStart+mb)
	h.mu.Unlock()
	want := rolling.Key{Path: h.path, Hash: h.hash, Size: h.size, Generation: gen, File: h.fileID}
	if f.offers != 1 || f.key != want || f.start != gapStart || f.end != gapStart+mb {
		t.Fatalf("wrong offer: %+v", f)
	}
	if verifyRolling(want, gapStart, make([]byte, 4096)) {
		t.Fatal("saved bytes from a missing resident piece")
	}
	engineQuiet(t, fe)
	replacement := raCache.OpenSource(h.path, h.hash, h.fileID+1, h.size)
	defer replacement.Release()
	defer tailFillTargets.Delete(h.path)
	if !rememberOpenTarget(replacement, h.path, h.hash, h.fileID+1, h.size, false) {
		t.Fatal("replacement bind")
	}
	if f.forgotten != 1 || h.cachedRun(gapStart, gapStart+mb) != 0 {
		t.Fatal("replacement retained old coverage")
	}
	rollingDisplaced(h.path, gen, gapStart, gapStart+mb)
	if f.offers != 1 {
		t.Fatal("late eviction revived a retired generation")
	}
}

func TestRollingRejectsScansAndKeepsSecondary(t *testing.T) {
	_, h, f := rollingPlayback(t)
	gen := h.ram.Generation()
	entry, _ := app.playbackRegistry.LoadAndDelete(h.path)
	rollingDisplaced(h.path, gen, gapStart, gapStart+mb)
	if f.offers != 0 {
		t.Fatal("saved a scan")
	}
	app.playbackRegistry.Store(h.path, entry)
	other := engineHandle(h.path, h.size)
	other.ram = h.ram.Retain()
	other.openHash = h.hash
	other.streamedOnce.Store(true)
	other.seqRun.Store(secondaryProof)
	other.sequentialBytes.Store(secondaryBytes)
	other.lastRead.Store(time.Now().UnixNano())
	other.lastOff = gapStart
	app.activeHandles.Store(other, true)
	atomic.StoreInt64(&h.lastOff, gapStart+8*mb)
	rollingDisplaced(h.path, gen, gapStart, gapStart+4*mb)
	if f.offers != 1 || f.start != gapStart {
		t.Fatal("ignored earlier reader")
	}
	rollingProgress(h)
	if f.trimmed > gapStart {
		t.Fatal("trimmed past the other reader")
	}
	_ = other.Release(t.Context())
	rollingProgress(h)
	if f.forgotten != 0 || f.trimmed != gapStart+8*mb {
		t.Fatalf("premature retirement or stale trim: %+v", f)
	}
	_ = h.Release(t.Context())
	if f.forgotten != 1 {
		t.Fatal("last release left data behind")
	}
}

func TestRollingReadAttributionAndFallback(t *testing.T) {
	fe, h, f := rollingPlayback(t)
	s := &TTFFSession{path: h.path, hash: h.hash, size: h.size, fileIndex: h.fileID}
	sessions.Store(h.path, s)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+8*mb)
	raCache.Put(h.path, gapStart, gapStart+4095, make([]byte, 4096))
	if got := readBytes(t, h, 4096, gapStart); !bytes.Equal(got, make([]byte, 4096)) || f.reads != 0 {
		t.Fatal("rolling took priority over RAM")
	}
	if got := readBytes(t, h, 4096, gapStart+4096); !bytes.Equal(got, bytes.Repeat([]byte{0xff}, 4096)) {
		t.Fatal("missed SSD hit")
	}
	engineQuiet(t, fe)
	if got := s.deliverySnapshot(); got != (deliveryStats{RAMBytes: 4096, RollingBytes: 4096, TorrentBytes: 8192}) ||
		s.record(time.Time{}, false).BytesRollingHit != 4096 || s.servedByNet.Load() {
		t.Fatalf("wrong origin: %+v", got)
	}
	f.fail = true
	off := gapStart + 4*mb
	if got := readBytes(t, h, 4096, off); !bytes.Equal(got, wantPattern(4096, off)) || s.deliverySnapshot().FetchBytes != 4096 {
		t.Fatal("failed rolling copy leaked into demand")
	}
}

func TestRollingMixedRead(t *testing.T) {
	for _, ramFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "RAM first", false: "SSD first"}[ramFirst], func(t *testing.T) {
			fe, h, _ := rollingPlayback(t)
			s := &TTFFSession{path: h.path, hash: h.hash, fileIndex: h.fileID, size: h.size}
			sessions.Store(h.path, s)
			disk, ram := gapStart, gapStart+4096
			if ramFirst {
				disk, ram = ram, disk
			}
			rollingDisplaced(h.path, h.ram.Generation(), disk, disk+4096)
			raCache.Put(h.path, ram, ram+4095, make([]byte, 4096))
			want := make([]byte, 8192)
			copy(want[disk-gapStart:], bytes.Repeat([]byte{0xff}, 4096))
			if got := readBytes(t, h, 8192, gapStart); !bytes.Equal(got, want) {
				t.Fatal("mixed bytes differ")
			}
			if got := s.deliverySnapshot(); got != (deliveryStats{RAMBytes: 4096, RollingBytes: 4096, TorrentBytes: 8192}) ||
				s.reads.Load() != 1 || s.lastOff.Load() != gapStart || s.lastEnd.Load() != gapStart+8192 {
				t.Fatalf("mixed read counted incorrectly: %+v, reads=%d", got, s.reads.Load())
			}
			engineQuiet(t, fe)
		})
	}
}

func TestRollingRetiredDuringRead(t *testing.T) {
	_, h, f := rollingPlayback(t)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+4096)
	f.onRead = func() { raCache.Retire(h.path) }
	before := deliverySnapshot()
	if got, errno := h.Read(t.Context(), make([]byte, 4096), gapStart); errno == 0 || got != nil || deliverySnapshot() != before {
		t.Fatal("credited an obsolete read")
	}
}

// A failed refetch cannot invalidate a previously verified SSD copy.
// Neither the responsive RAM chunk nor a late refill is proof for a new
// offer. The real resident verifier sees no completed piece in this test.
func TestRollingHashFailureDropsOnlyResponsiveCopies(t *testing.T) {
	fe, h, f := rollingPlayback(t)
	watchPath(t, h.path, h.hash, h.fileID, h.size)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
	spans := []torr.FileSpan{{FileID: h.fileID, Lo: gapStart, Hi: gapStart + mb, Size: h.size}}
	for _, first := range []bool{true, false} {
		putChunk(h.path, gapStart)
		if verifyRolling(f.key, gapStart, make([]byte, 4096)) {
			t.Fatal("responsive bytes passed resident verification")
		}
		dropPieceCopies(h.hash, spans, first)
		if raCache.Exists(h.path, gapStart) || f.forgotten != 0 || f.offers != 1 {
			t.Fatalf("wrong invalidation on first=%v", first)
		}
	}
	if got := readBytes(t, h, 4096, gapStart); !bytes.Equal(got, bytes.Repeat([]byte{0xff}, 4096)) {
		t.Fatal("lost the checked copy after a failed refetch")
	}
	engineQuiet(t, fe)
}

func TestRollingReclaimsAbandonedLeadAfterBackwardSeek(t *testing.T) {
	_, h, f := rollingPlayback(t)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
	landing := gapStart - 80*mb
	atomic.StoreInt64(&h.lastOff, landing)
	rollingBackseek(h, landing)
	if f.forgotten != 1 {
		t.Fatal("abandoned lead kept the per-file reservation")
	}
}

func TestRollingGapAheadAndPumpUseUnion(t *testing.T) {
	fe, h, ps := gapPump(t)
	f := installRollingFixture(t, h)
	const chunk = 4 * mb
	const end = gapStart + 2*chunk
	rollingDisplaced(h.path, h.ram.Generation(), h.requestEnd, end)
	s := &TTFFSession{path: h.path, hash: h.hash, fileIndex: h.fileID, size: h.size}
	withAheadSources(t, &native.FilePieceMap{PieceLen: chunk, First: int(gapStart / chunk), Complete: []bool{false, true, true, false}}, sessionCacheRun)
	var v sessionView
	s.fillAheadRange(&v, h.lastOff, h.requestEnd)
	if v.RollingBytes == nil || *v.RollingBytes != f.end-f.start || v.RollingAheadBytes == nil || *v.RollingAheadBytes != end-h.requestEnd ||
		v.AheadBytes == nil || *v.AheadBytes != end+chunk-h.requestEnd {
		t.Fatalf("incorrect union: %+v", v)
	}
	var g pumpGap
	if g.repair(t.Context(), h, ps, end, chunk, h.lastOff, gapShare(h, chunk)) {
		t.Fatal("repair ran over cached range")
	}
	reader := &fakeReader{}
	if stop, next := h.pumpChunkWithBudget(reader, end-chunk, chunk, h.lastOff, 1, 64*mb, h.ram); stop || next != end || len(reader.readCalls()) != 0 {
		t.Fatal("pump reread cached range")
	}
	if f.reads != 0 {
		t.Fatal("coverage opened a disk read")
	}
	engineQuiet(t, fe)
}

func TestRollingDisplacedAfterDelivery(t *testing.T) {
	_, h, f := rollingPlayback(t)
	gen := h.ram.Generation()
	rollingDisplaced(h.path, gen, gapStart+mb, gapStart+2*mb)
	raCache.Put(h.path, gapStart, gapStart+8191, make([]byte, 8192))
	readBytes(t, h, 4096, gapStart)
	if f.trimmed != gapStart+4096 {
		t.Errorf("trimmed to %d, want delivered end %d", f.trimmed, gapStart+4096)
	}
	rollingDisplaced(h.path, gen, gapStart, gapStart+4096)
	if f.offers != 1 {
		t.Fatal("offered already delivered range")
	}
	rollingDisplaced(h.path, gen, gapStart, gapStart+8192)
	if f.offers != 2 || f.start != gapStart+4096 || f.end != gapStart+8192 {
		t.Fatalf("wrong unread suffix: %+v", f)
	}
}

func TestRollingLateReplyCannotUndoSeek(t *testing.T) {
	_, h, f := rollingPlayback(t)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
	f.onRead = func() {
		f.onRead = nil
		readBytes(t, h, 4096, gapStart)
	}
	readBytes(t, h, 4096, gapStart+mb/2)
	if got := playbackOffsets(h.path); len(got) != 1 || got[0] != gapStart+4096 || f.trimmed != gapStart+4096 {
		t.Fatalf("older read displaced seek, positions %v, trimmed %d", got, f.trimmed)
	}
}

func TestRollingBackseekInsideRAMBudget(t *testing.T) {
	for _, tt := range []struct {
		name           string
		jump           int64
		other, covered bool
		wantForget     int
	}{
		{"ordinary skip", gb, false, false, 0},
		{"abandoned allowance", 2 * gb, false, false, 1},
		{"landing cached", 2 * gb, false, true, 0},
		{"secondary still active", 2 * gb, true, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, h, f := rollingPlayback(t)
			cfg := *gc()
			cfg.ReadAheadBudget = 3 * gb
			globalConfig.Store(&cfg)
			origin := gapStart + tt.jump
			if tt.covered {
				rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
			}
			atomic.StoreInt64(&h.lastOff, origin)
			if !tt.covered {
				rollingDisplaced(h.path, h.ram.Generation(), origin, origin+mb)
			}
			if tt.other {
				other := engineHandle(h.path, h.size)
				other.lastOff = origin + 8*mb
				other.lastRead.Store(time.Now().UnixNano())
				other.seqRun.Store(secondaryProof)
				other.sequentialBytes.Store(secondaryBytes)
				registerHandle(t, other)
			}
			readBytes(t, h, 4096, gapStart)
			if f.offers != 1 || f.forgotten != tt.wantForget {
				t.Fatalf("offers %d, forgotten %d, want %d", f.offers, f.forgotten, tt.wantForget)
			}
		})
	}
}

func TestRollingCancelledReplyNotDelivered(t *testing.T) {
	_, h, f := rollingPlayback(t)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onRead = cancel
	if result, errno := h.Read(ctx, make([]byte, 4096), gapStart); result != nil || errno == 0 {
		t.Fatalf("cancelled read returned %v, %v", result, errno)
	}
	if got := playbackOffsets(h.path); len(got) != 1 || got[0] != gapStart || f.trimmed != 0 {
		t.Fatalf("cancelled reply advanced playback, positions %v, trimmed %d", got, f.trimmed)
	}
}

func TestRollingProgressUsesEarliestDelivery(t *testing.T) {
	_, h, f := rollingPlayback(t)
	masterDataSemaphore = make(chan struct{}, 1) // no speculative secondary fills
	earlier := engineHandle(h.path, h.size)
	earlier.lastOff = gapStart - probeStep
	earlier.lastRead.Store(time.Now().UnixNano())
	earlier.seqRun.Store(secondaryProof + 5)
	earlier.sequentialBytes.Store(secondaryBytes)
	earlier.streamedOnce.Store(true)
	earlier.ram = h.ram.Retain()
	t.Cleanup(earlier.ram.Release)
	registerHandle(t, earlier)
	atomic.StoreInt64(&h.lastOff, gapStart+8*mb)
	rollingDisplaced(h.path, h.ram.Generation(), gapStart, gapStart+mb)
	raCache.Put(h.path, gapStart, gapStart+probeStep-1, make([]byte, probeStep))
	readBytes(t, earlier, probeStep, gapStart)
	if f.trimmed != gapStart+probeStep {
		t.Fatalf("earliest delivered end %d, want %d", f.trimmed, gapStart+probeStep)
	}
}
