package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/readahead"
)

const (
	replayChunk = 16 * mb
	replayTick  = 500 * time.Millisecond
	replayDrop  = 162 * time.Second
	replayEnd   = 300 * time.Second
)

// TestPumpGapReplay is an opt-in simulation (up to 3 GiB of RAM payload).
// FLODNI_GAP_REPLAY=1 go test -v -count=1 -run '^TestPumpGapReplay$' ./internal/daemon
// One visit per pump per tick, with immediate full-chunk delivery, real pacing
// and no retained engine pieces. This isolates RAM holes, without FUSE,
// predictive reads, network timing, or any inference about a player's buffer.
func TestPumpGapReplay(t *testing.T) {
	if os.Getenv("FLODNI_GAP_REPLAY") != "1" {
		t.Skip("manual read-ahead replay")
	}
	for _, budget := range []int64{256, 512, 1024, 2048, 3072} {
		for _, mode := range []string{"solo", "burst", "joins", "holes"} {
			t.Run(fmt.Sprintf("%d/%s", budget, mode), func(t *testing.T) {
				runGapReplay(t, budget*mb, mode)
			})
		}
	}
}

type replayReader struct {
	mbps    int
	start   time.Duration
	h       *MkvHandle
	ps      *NativePumpState
	stream  fakeReader
	gaps    pumpGap
	history dashboardActivityHistory

	data                                         []byte
	seen                                         map[int64]bool
	fetched, duplicate, demand, delivered        int64
	attempts, publications, gains, restoredBytes int64
	ahead                                        []int64
	unknown, below15, below30, below60           int
	shorter, longer                              int
	gapCount, gapTicks                           int
	missing, target                              int64
	restore                                      time.Duration
}

func runGapReplay(t *testing.T, budget int64, mode string) {
	fe := useEngineReadPath(t)
	cfg := *gc()
	cfg.ReadAheadBase, cfg.ReadAheadBudget = replayChunk, budget
	globalConfig.Store(&cfg)
	raCache = readahead.New(readahead.Config{
		Base: func() int64 { return gc().ReadAheadBase }, Budget: func() int64 { return gc().ReadAheadBudget },
		Logf: func(string, ...any) {}, Go: func(f func()) { f() }, PlaybackOffsets: playbackOffsets,
	})
	raCache.AnchorPoolToConfig()
	readBufferPool = &sync.Pool{New: func() any { b := make([]byte, replayChunk); return &b }}
	oldPieces, oldBounded, oldPacer := sessionFilePieces, pumpGapFilePieces, fillPace
	t.Cleanup(func() { sessionFilePieces, pumpGapFilePieces, fillPace = oldPieces, oldBounded, oldPacer })
	fillPace = newFillPacer(realPaceClock())
	sessionFilePieces = func(_ string, _ int, from, limit int64) *native.FilePieceMap {
		const piece = 4 * mb
		first := from / piece
		return &native.FilePieceMap{PieceLen: piece, First: int(first), Complete: make([]bool, (limit+piece-1)/piece-first)}
	}
	pumpGapFilePieces = func(hash string, file int, from, limit int64, maxPieces int) *native.FilePieceMap {
		pm := sessionFilePieces(hash, file, from, limit)
		if len(pm.Complete) > maxPieces {
			return nil
		}
		return pm
	}
	readers := []*replayReader{
		{mbps: 7}, {mbps: 20, start: 10 * time.Second},
		{mbps: 10, start: 80 * time.Second}, {mbps: 49, start: 90 * time.Second},
	}
	if mode == "solo" {
		readers = []*replayReader{{mbps: 10}}
	}
	fe.blockContextFn = func(_ context.Context, _ string, file int, off int64, p []byte) (int, error) {
		return readers[file-1].fetch(p, off)
	}
	data, dest := pattern(int(replayChunk+251)), make([]byte, 128<<10)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for elapsed := time.Duration(0); elapsed < replayEnd; elapsed += replayTick {
			for i, r := range readers {
				if elapsed == r.start {
					r.open(t, i+1, data)
				}
			}
			for _, r := range readers {
				age := elapsed - r.start
				if age < 0 {
					continue
				}
				if mode == "holes" && elapsed == replayDrop && (r.mbps == 10 || r.mbps == 49) {
					r.inject(t)
				}
				if age%dashboardActivityTick == 0 {
					r.history.sample(time.Now(), r.delivered, nil)
				}
				if age >= aheadWarmupGrace {
					r.sample(t, elapsed)
				}
			}
			for _, r := range readers {
				if elapsed < r.start {
					continue
				}
				r.pump(t)
				period := replayTick
				if mode == "burst" {
					period = 4 * time.Second
				}
				if (elapsed-r.start+replayTick)%period == 0 {
					r.read(t, dest, int64(r.mbps)*125000*int64(period)/int64(time.Second))
				}
			}
			if used, _, _ := raCache.Stats(); used > budget {
				t.Fatalf("RAM payload %d > budget %d", used, budget)
			}
			next := start.Add(elapsed + replayTick)
			if time.Now().After(next) {
				t.Fatal("pump visits exceeded tick")
			}
			time.Sleep(time.Until(next))
		}
		p := raCache.PlaybackProtection()
		if p.Positions != int64(len(readers)) || p.ProtectedBytes <= 0 {
			t.Fatalf("inactive protection in replay: %+v", p)
		}
		e := raCache.EvictionsByReason()
		t.Logf("CACHE mode=%s mib=%d idle=%d behind=%d ahead=%d near=%d protected_bytes=%d protected_evictions=%d", mode, budget/mb, e[0], e[1], e[2], raCache.NearPlayerEvictions(), p.ProtectedBytes, p.ProtectedEvictions)
	})
	for _, r := range readers {
		r.report(t, mode, budget)
	}
}

func (r *replayReader) open(t *testing.T, file int, data []byte) {
	path := fmt.Sprintf("/test/replay-%d.mkv", file)
	registerPump(t, path, true)
	r.ps = pumpStateFor(path)
	h := engineHandle(path, 16*gb)
	r.h, h.fileID, h.pumpState = h, file, r.ps
	r.data, r.seen = data, make(map[int64]bool)
	r.stream.readFn = func(_ int, p []byte, off int64) (int, error) { return r.fetch(p, off) }
	h.state.Store(stateStreaming)
	h.isPrimaryHandle.Store(true)
	h.streamedOnce.Store(true)
	h.seqRun.Store(primaryProofReads)
	h.requestEnd = int64(file) * gb
	h.lastOff = h.requestEnd - 1
	h.lastRead.Store(time.Now().UnixNano())
	r.ps.startedAt.Store(time.Now().UnixNano())
	r.ps.startOff.Store(h.requestEnd)
	r.ps.pumpOff.Store(h.requestEnd)
	takeSlot(h)
	app.activeHandles.Store(h, true)
	t.Cleanup(func() { app.activeHandles.Delete(h); <-masterDataSemaphore })
}

func (r *replayReader) inject(t *testing.T) {
	// Leave the current partial chunk intact. At larger budgets also
	// leave the next one, then remove up to five contiguous chunks.
	first := (r.h.lastOff/replayChunk + 1) * replayChunk
	if gc().ReadAheadBudget >= 1024*mb {
		first += replayChunk
	}
	r.target = min(first+5*replayChunk, r.ps.pumpOff.Load())
	n, dropped := raCache.Drop(r.h.path, first, r.target)
	if n < 2 || dropped != r.target-first {
		t.Fatalf("incomplete hole setup: %d chunks, %d of %d bytes", n, dropped, r.target-first)
	}
	t.Logf("DROP mbps=%d first=%d target=%d chunks=%d", r.mbps, first, r.target, n)
}

func (r *replayReader) content(off int64, n int) []byte {
	i := int((off + int64(r.h.fileID)) % 251)
	return r.data[i : i+n]
}

// Count source requests, not wire traffic. All source requests are
// aligned full chunks, so a repeated offset counts exactly one refetch.
func (r *replayReader) fetch(p []byte, off int64) (int, error) {
	r.fetched += int64(len(p))
	if r.seen[off] {
		r.duplicate += int64(len(p))
	}
	r.seen[off] = true
	return copy(p, r.content(off, len(p))), nil
}

func (r *replayReader) read(t *testing.T, dest []byte, n int64) {
	h := r.h
	for n > 0 {
		off := h.requestEnd
		base := off / replayChunk * replayChunk
		want := min(n, int64(len(dest)), base+replayChunk-off)
		if int64(raCache.CopyTo(h.path, off, off+want-1, dest[:want])) != want {
			r.demand++
			buf := make([]byte, replayChunk)
			_, _ = r.fetch(buf, base)
			raCache.Put(h.path, base, base+replayChunk-1, buf)
			if int64(raCache.CopyTo(h.path, off, off+want-1, dest[:want])) != want {
				t.Fatal("demand fill did not serve read")
			}
		}
		if !bytes.Equal(dest[:want], r.content(off, int(want))) {
			t.Fatalf("corrupt read at %d", off)
		}
		h.lastOff, h.requestEnd = off, off+want
		r.ps.playerOff = off
		h.lastRead.Store(time.Now().UnixNano())
		r.delivered += want
		n -= want
	}
}

func (r *replayReader) coverage() (int64, *int64) {
	h := r.h
	from := h.requestEnd
	limit := min(from+aheadScanCap, h.size)
	ahead, _, missing := computeAhead(from, limit, sessionFilePieces(h.hash, h.fileID, from, limit),
		func(off, end int64) int64 { return raCache.CoveredRun(h.path, off, end) })
	return ahead, missing
}

func (r *replayReader) pump(t *testing.T) {
	h, ps := r.h, r.ps
	b := currentPumpBudget(h.path)
	player, cursor := h.followOff(), ps.pumpOff.Load()
	share := b.share(gc().ReadAheadBudget, replayChunk)
	if pumpStrandedAhead(cursor, player, share) {
		cursor = player / replayChunk * replayChunk
		ps.pumpOff.Store(cursor)
	}
	before, _ := r.coverage()
	attempts, publications := pumpRepairAttempts.Load(), pumpRepairPublications.Load()
	repaired := r.gaps.repair(t.Context(), h, ps, cursor, replayChunk, player, share)
	r.attempts += pumpRepairAttempts.Load() - attempts
	r.publications += pumpRepairPublications.Load() - publications
	if repaired {
		after, _ := r.coverage()
		if after > before {
			r.gains++
			r.restoredBytes += after - before
		}
		return
	}
	if chunkWithinLead(cursor, player, pumpLeadLimit(share, replayChunk)) {
		stop, next := h.pumpChunkWithBudget(&r.stream, cursor, replayChunk, player, b.playing, share, nil)
		if stop {
			t.Fatal("unexpected pump stop")
		}
		ps.pumpOff.Store(next)
	}
}

// Observe before each pump visit. Track the first missing byte alongside
// reader progress. Restore is the first sample covering the entire original
// hole, including the reader's progress, independent of publication count.
// A trace with missing=0 ends an episode. Only Dashboard estimates can
// be missing here: the fixture supplies the full piece bitmap on every sample.
func (r *replayReader) sample(t *testing.T, elapsed time.Duration) {
	ahead, missing := r.coverage()
	r.ahead = append(r.ahead, ahead)
	cursor, end := r.ps.pumpOff.Load(), r.h.requestEnd
	var gap int64
	if missing != nil && *missing < cursor {
		gap = *missing
		r.gapTicks++
		if r.missing == 0 {
			r.gapCount++
		}
	}
	if gap != r.missing {
		t.Logf("TRACE mbps=%d t=%v end=%d cursor=%d missing=%d", r.mbps, elapsed, end, cursor, gap)
		r.missing = gap
	}
	if r.target > 0 && r.restore == 0 && end+ahead >= r.target {
		r.restore = elapsed - replayDrop
	}
	a, _ := r.history.snapshot(time.Now(), &ahead)
	if a == nil || a.BufferSeconds == nil {
		r.unknown++
		return
	}
	seconds := *a.BufferSeconds
	if seconds < 15 {
		r.below15++
	}
	if seconds < 30 {
		r.below30++
	}
	if seconds < 60 {
		r.below60++
	}
	nominal := ahead / (int64(r.mbps) * 125000)
	if seconds < nominal {
		r.shorter++
	}
	if seconds > nominal {
		r.longer++
	}
}

func (r *replayReader) report(t *testing.T, mode string, budget int64) {
	period := replayTick
	if mode == "burst" {
		period = 4 * time.Second
	}
	scheduled := int64((replayEnd-r.start).Truncate(period)/time.Second) * int64(r.mbps) * 125000
	if r.delivered != scheduled || (r.target > 0 && r.restore == 0) {
		t.Fatalf("reader %d Mbps delivered %d of %d, restore=%v", r.mbps, r.delivered, scheduled, r.restore)
	}
	// With four-second bursts, every other two-second Dashboard interval
	// has no delivery. Allow one extra interval at a sample boundary.
	maxUnknown := 0
	if mode == "burst" {
		maxUnknown = len(r.ahead)/2 + int(dashboardActivityTick/replayTick)
	}
	if r.unknown > maxUnknown {
		t.Fatalf("%d unknown estimates, expected at most %d", r.unknown, maxUnknown)
	}
	slices.Sort(r.ahead)
	t.Logf("READER mode=%s mib=%d mbps=%d samples=%d min=%d p10=%d unknown=%d lt15=%v lt30=%v lt60=%v shorter=%d longer=%d gaps=%d gapTime=%v restore=%v attempts=%d published=%d gains=%d gainedBytes=%d source=%d repeated=%d demand=%d delivered=%d scheduled=%d",
		mode, budget/mb, r.mbps, len(r.ahead), r.ahead[0], r.ahead[(len(r.ahead)-1)/10], r.unknown,
		time.Duration(r.below15)*replayTick, time.Duration(r.below30)*replayTick, time.Duration(r.below60)*replayTick, r.shorter, r.longer,
		r.gapCount, time.Duration(r.gapTicks)*replayTick, r.restore, r.attempts, r.publications, r.gains, r.restoredBytes,
		r.fetched, r.duplicate, r.demand, r.delivered, scheduled)
}
