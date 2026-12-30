package daemon

import (
	"context"
	"flodni/internal/promtext"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLeadBudget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		budget, streams int64
		want            int64
	}{
		{"no stream keeps the whole budget", 1024 * mb, 0, 1024 * mb},
		{"one stream keeps the whole budget", 1024 * mb, 1, 1024 * mb},
		{"two streams split it", 1024 * mb, 2, 512 * mb},
		{"six streams split it", 1024 * mb, 6, 1024 * mb / 6},
		{"the floor holds when the split goes below it", 64 * mb, 6, minLeadShare},
		{"a budget under the floor stays whole", 20 * mb, 3, 20 * mb},
		{"a zero budget stays zero", 0, 4, 0},
	}
	for _, c := range cases {
		if got := leadBudget(c.budget, c.streams); got != c.want {
			t.Errorf("%s: leadBudget(%d, %d) = %d, want %d", c.name, c.budget, c.streams, got, c.want)
		}
	}
}

func TestStreamLeadLimit(t *testing.T) {
	t.Parallel()
	const chunk = 16 * mb
	cases := []struct {
		name            string
		budget, streams int64
		chunk, want     int64
	}{
		{"one stream is today's limit", 1024 * mb, 1, chunk, pumpLeadLimit(1024*mb, chunk)},
		{"one stream, budget minus three chunks", 1024 * mb, 1, chunk, 1024*mb - 3*chunk},
		{"two streams", 1024 * mb, 2, chunk, 512*mb - 3*chunk},
		{"six streams", 1024 * mb, 6, chunk, 1024*mb/6 - 3*chunk},
		{"the floor", 64 * mb, 6, 4 * mb, minLeadShare - 3*4*mb},
		{"two chunks at least for a crowded big chunk", 64 * mb, 8, 16 * mb, 2*16*mb - 16*mb},
		{"a budget under one chunk", 8 * mb, 3, 16 * mb, 8 * mb},
		{"no chunk size", 100 * mb, 2, 0, 50 * mb},
	}
	for _, c := range cases {
		got := streamLeadLimit(c.budget, c.streams, c.chunk)
		if got != c.want {
			t.Errorf("%s: streamLeadLimit(%d, %d, %d) = %d, want %d", c.name, c.budget, c.streams, c.chunk, got, c.want)
		}
		if c.budget > 0 && c.chunk > 0 && got < min(c.chunk, c.budget) {
			t.Errorf("%s: limit %d is under one chunk", c.name, got)
		}
	}
}

// registerPump registers a pump for path; playing marks the path as a confirmed playback.
func registerPump(t *testing.T, path string, playing bool) {
	t.Helper()
	app.activePumps.Store(path, &NativePumpState{path: path})
	t.Cleanup(func() { app.activePumps.Delete(path) })
	if playing {
		app.playbackRegistry.Store(path, &PlaybackState{Path: path, IsHealthy: true})
		t.Cleanup(func() { app.playbackRegistry.Delete(path) })
	}
}

func TestPlayingPumpCount(t *testing.T) {
	newTestApp(t)
	if n := currentPumpBudget("").playing; n != 0 {
		t.Fatalf("empty registry: %d", n)
	}
	registerPump(t, "/a", true)
	registerPump(t, "/b", true)
	for i := 0; i < 5; i++ {
		registerPump(t, fmt.Sprintf("/scan%d", i), false) // scan, paused or grace pumps
	}
	if n := currentPumpBudget("").playing; n != 2 {
		t.Fatalf("two playing pumps and five others: %d", n)
	}
	app.activePumps.Delete("/a")
	if n := currentPumpBudget("").playing; n != 1 {
		t.Fatalf("one playing pump: %d", n)
	}
}

// One viewer plus scan pumps: the viewer's lead is the single-stream lead; two viewers halve it.
func TestScanPumpsDoNotShrinkAViewersLead(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, 4 MiB chunks
	const chunk = 4 * mb
	viewer := engineHandle("/test/viewer-1.mkv", 4*gb)
	registerPump(t, viewer.path, true)
	scans := make([]*MkvHandle, 5)
	for i := range scans {
		scans[i] = engineHandle(fmt.Sprintf("/test/scan-%d.mkv", i), 4*gb)
		registerPump(t, scans[i].path, false)
	}
	if n := currentPumpBudget(viewer.path).streams; n != 1 {
		t.Fatalf("viewer divisor with five scan pumps = %d, want 1", n)
	}
	if n := currentPumpBudget(scans[0].path).streams; n != 2 {
		t.Fatalf("a scan pump's own divisor = %d, want playing+1 = 2", n)
	}
	// The viewer may lead by the single-stream limit: a chunk that far ahead is read.
	single := pumpLeadLimit(gc().ReadAheadBudget, chunk)
	rd := &fakeReader{}
	player := 100 * mb
	if _, next := viewer.nativePumpChunk(rd, player+single/chunk*chunk, chunk, player); len(rd.readCalls()) != 1 || next == player+single/chunk*chunk {
		t.Fatalf("the viewer's pump was held back at its single-stream lead (reads %d)", len(rd.readCalls()))
	}
	registerPump(t, "/test/viewer-2.mkv", true)
	if n := currentPumpBudget(viewer.path).streams; n != 2 {
		t.Fatalf("two viewers: divisor %d, want 2", n)
	}
	if got, want := currentPumpBudget(viewer.path).leadLimit(gc().ReadAheadBudget, chunk), gc().ReadAheadBudget/2-3*chunk; got != want {
		t.Fatalf("two viewers: lead %d, want %d", got, want)
	}
	if n := currentPumpBudget(viewer.path).streams; n != 2 {
		t.Fatalf("divisor %d", n)
	}
}

// A pump parked a budget ahead of its player while it ran alone must rejoin the player once a
// second stream shrinks its share: stranded means more than twice the share ahead.
func TestStrandedPumpReanchorsWhenTheShareShrinks(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, 4 MiB chunks
	const chunk, size = 4 * mb, 4 * gb
	const path = "/test/share-strand.mkv"
	player := 100 * mb
	h, ps := pumpHandle(path, size)
	h.lastActivityTime = time.Now()
	registerPump(t, path, true)
	registerPump(t, "/test/share-strand-other.mkv", true)
	primary := engineHandle(path, size)
	primary.isPrimaryHandle.Store(true)
	primary.lastOff = player
	registerHandle(t, primary)
	limit := gc().ReadAheadBudget/2 - 3*chunk // two playing streams
	// The chunks the pump will walk over are cached already: it must not fetch them.
	for o := player; o <= player+limit; o += chunk {
		raCache.Put(path, o, o+chunk-1, wantPattern(int(chunk), o))
	}
	rd := &fakeReader{}
	takeSlot(h)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	// Parked just past the budget ahead: within 2x the budget, beyond 2x the two-stream share.
	h.nativePump(ctx, rd, player+gc().ReadAheadBudget+chunk, ps)
	if off := ps.pumpOff.Load(); off < player || off > player+limit+chunk {
		t.Fatalf("pump offset %d MiB is not back at the player (%d MiB) within its share", off/mb, player/mb)
	}
	if n := len(rd.readCalls()); n != 0 {
		t.Fatalf("the re-anchored pump fetched %d cached chunks: %+v", n, rd.readCalls())
	}
}

// The transition: A ran alone and filled the cache to the single-stream lead; B starts.
// B's pump writes evict A's oldest chunks, the ones just ahead of A's player. The pumps'
// leads fit the budget together now, but the eviction order across streams is the cache's.
func TestSecondStreamDoesNotEvictTheFirstStreamsLead(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, 4 MiB chunks
	const chunk, size = 4 * mb, 4 * gb
	a, b := engineHandle("/test/trans-a.mkv", size), engineHandle("/test/trans-b.mkv", size)
	registerPump(t, a.path, true)
	rd := &fakeReader{}
	playerA, playerB := 100*mb, 100*mb
	for _, h := range []*MkvHandle{a, b} { // two viewers: the cache knows where each player is
		h.isPrimaryHandle.Store(true)
		h.lastOff = 100 * mb
	}
	registerHandle(t, a, b)
	offA, offB := playerA, playerB
	for { // A alone, up to the single-stream lead
		_, next := a.nativePumpChunk(rd, offA, chunk, playerA)
		if next == offA {
			break
		}
		offA = next
	}
	registerPump(t, b.path, true)
	for {
		_, next := b.nativePumpChunk(rd, offB, chunk, playerB)
		if next == offB {
			break
		}
		offB = next
	}
	window := gc().ReadAheadBudget/2 - 4*chunk
	if !cachedAcross(a.path, playerA, playerA+window-1) {
		t.Fatalf("stream A lost chunks within %d bytes ahead of its player", window)
	}
}

func TestNativePumpWithNoReaderLeavesNoZombieEntry(t *testing.T) {
	useEngineReadPath(t)
	const path = "/test/nil-reader-zombie.mkv"
	h, ps := pumpHandle(path, 10*mb)
	takeSlot(h)
	app.activePumps.Store(path, ps)
	t.Cleanup(func() { app.activePumps.Delete(path) })
	h.nativePump(context.Background(), nil, 0, ps)
	if _, ok := app.activePumps.Load(path); ok {
		t.Error("a pump that never started must not stay registered")
	}
}

// Two pumps share a budget that fits one stream's lead twice over only if each holds its
// share. Neither may lead past its share, and the chunks just ahead of each player must
// stay cached: the evictions (oldest written first) fall behind the players.
func TestConcurrentPumpsKeepTheirShareAhead(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, 4 MiB chunks
	const chunk, size = 4 * mb, 4 * gb
	budget := gc().ReadAheadBudget
	paths := []string{"/test/share-a.mkv", "/test/share-b.mkv"}
	handles := make([]*MkvHandle, len(paths))
	pumpOff := make([]int64, len(paths))
	player := make([]int64, len(paths))
	rd := &fakeReader{}
	for i, p := range paths {
		handles[i] = engineHandle(p, size)
		registerPump(t, p, true)
		player[i] = 100 * mb
		pumpOff[i] = player[i]
	}
	limit := budget/2 - 3*chunk // two streams: half the budget minus the slack, spelled out
	ev0 := raCache.Evictions()

	for round := 0; round < 25; round++ {
		for i := range paths {
			for { // pump until the hard limit holds it
				stop, next := handles[i].nativePumpChunk(rd, pumpOff[i], chunk, player[i])
				if stop {
					t.Fatalf("pump %d stopped at %d", i, pumpOff[i])
				}
				if next == pumpOff[i] {
					break
				}
				pumpOff[i] = next
			}
			if lead := pumpOff[i] - player[i]; lead > limit+chunk {
				t.Fatalf("round %d: pump %d leads %d, over its share %d (+ one chunk)", round, i, lead, limit)
			}
		}
		for i, p := range paths {
			ahead := limit - chunk // inside the window the player's next reads fall in
			if !cachedAcross(p, player[i], player[i]+ahead-1) {
				t.Fatalf("round %d: stream %d lost chunks within %d bytes ahead of its player (evictions %d)", round, i, ahead, raCache.Evictions()-ev0)
			}
			player[i] += chunk // the players advance one chunk per round
		}
	}
}

func TestLeadShareGauges(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, base 4 MiB
	gauge := func() string {
		var w promtext.Writer
		collectReadAheadProm(&w)
		return string(w.Bytes())
	}
	if body := gauge(); !strings.Contains(body, "flodni_playing_pumps 0\n") ||
		!strings.Contains(body, fmt.Sprintf("flodni_pump_lead_limit_bytes %d\n", 64*mb-3*4*mb)) {
		t.Fatalf("no pump: single-stream limit expected:\n%s", body)
	}
	registerPump(t, "/g1", true)
	registerPump(t, "/g2", true)
	registerPump(t, "/g3", false) // not playing: not counted
	if body := gauge(); !strings.Contains(body, "flodni_playing_pumps 2\n") ||
		!strings.Contains(body, fmt.Sprintf("flodni_pump_lead_limit_bytes %d\n", 32*mb-3*4*mb)) {
		t.Fatalf("two pumps: half the budget minus slack expected:\n%s", body)
	}
}

// A primary handle at offset 0 (the first read, or an MP4 reading back from its moov) is a
// player: the cache must not treat the path as having none and evict its first chunk.
func TestRaPlayerOffFindsAPrimaryAtZero(t *testing.T) {
	useEngineReadPath(t)
	const path = "/test/player-at-zero.mkv"
	if _, ok := raPlayerOff(path); ok {
		t.Fatal("a path with no handle has no player")
	}
	h := engineHandle(path, 4*gb)
	h.lastOff = 0
	registerHandle(t, h)
	if _, ok := raPlayerOff(path); ok {
		t.Fatal("a handle that is not primary is not a player")
	}
	h.isPrimaryHandle.Store(true)
	if off, ok := raPlayerOff(path); !ok || off != 0 {
		t.Fatalf("primary at 0: got (%d, %v), want (0, true)", off, ok)
	}
	h.lastOff = 12 * mb
	if off, ok := raPlayerOff(path); !ok || off != 12*mb {
		t.Fatalf("primary at 12 MiB: got (%d, %v)", off, ok)
	}
}

// With a primary at 0 and the cache over budget, chunk 0 stays; the farthest chunk goes.
func TestPrimaryAtZeroKeepsChunkZeroOverBudget(t *testing.T) {
	useEngineReadPath(t) // budget 64 MiB, 4 MiB chunks
	const chunk, path = 4 * mb, "/test/player-at-zero-keep.mkv"
	h := engineHandle(path, 4*gb)
	h.lastOff = 0
	h.isPrimaryHandle.Store(true)
	registerHandle(t, h)
	for i := int64(0); i < 16; i++ { // fills the budget exactly
		raCache.Put(path, i*chunk, (i+1)*chunk-1, wantPattern(int(chunk), i*chunk))
	}
	raCache.Put(path, 16*chunk, 17*chunk-1, wantPattern(int(chunk), 16*chunk))
	if !raCache.Exists(path, 0) {
		t.Fatal("chunk 0 of a path with a primary at 0 was evicted")
	}
	if raCache.Exists(path, 15*chunk) {
		t.Fatal("the farthest chunk other than the new one should have gone")
	}
}

func TestPumpSnapsToPlaybackShare(t *testing.T) {
	useEngineReadPath(t)
	cfg := *gc()
	cfg.ReadAheadBudget = 3 * gb
	globalConfig.Store(&cfg)
	h, ps := pumpHandle("/test/share-snap.mkv", 8*gb)
	h.lastOff = gb
	h.isPrimaryHandle.Store(true)
	registerHandle(t, h)
	for _, path := range []string{h.path, "/b", "/c", "/d"} {
		registerPump(t, path, true)
	}
	app.activePumps.Store(h.path, ps)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rd := &fakeReader{readFn: func(i int, p []byte, off int64) (int, error) {
		cancel()
		return len(p), nil
	}}
	h.nativePump(ctx, rd, 0, ps)
	if calls := rd.readCalls(); len(calls) != 1 || calls[0].off != gb {
		t.Fatalf("3 GiB split over four streams, first fetch %v", calls)
	}
}

func TestPumpSeekResponsiveWithLargeRAM(t *testing.T) {
	for _, tt := range []struct {
		name    string
		landing int64
		want    int32
	}{
		{"ordinary skip", 2 * gb, 0},
		{"past old budget", 3*gb + mb, 1},
		{"tail probe", 8*gb - mb, 0},
		{"header probe", 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useEngineReadPath(t)
			cfg := *gc()
			cfg.ReadAheadBudget = 3 * gb
			globalConfig.Store(&cfg)
			h := engineHandle("/test/seek-budget.mkv", 8*gb)
			h.lastOff = gb
			h.isPrimaryHandle.Store(true)
			registerPump(t, h.path, true)
			rd := &fakeReader{}
			h.nativeReader = rd
			readBytes(t, h, 4096, tt.landing)
			if got := rd.interrupts.Load(); got != tt.want {
				t.Fatalf("interrupts %d, want %d", got, tt.want)
			}
		})
	}
}

func TestPumpInterruptUsesSampledShare(t *testing.T) {
	fe := useEngineReadPath(t)
	cfg := *gc()
	cfg.ReadAheadBudget = 3 * gb
	globalConfig.Store(&cfg)
	h := engineHandle("/test/share-interrupt.mkv", 8*gb)
	h.lastOff = gb
	h.isPrimaryHandle.Store(true)
	registerPump(t, h.path, true)
	ps := pumpStateFor(h.path)
	ps.seekShare.Store(3 * gb / 4)
	h.pumpState = ps
	rd := &fakeReader{}
	h.nativeReader = rd
	chunk := raCache.ChunkSize(h.path)
	raCache.Put(h.path, 2*gb, 2*gb+chunk-1, make([]byte, chunk))
	readBytes(t, h, 4096, 2*gb)
	if got := rd.interrupts.Load(); got != 1 {
		t.Fatalf("interrupts %d, want 1", got)
	}
	waitUntil(t, "landing check", flightFree(h.path, 2*gb))
	engineQuiet(t, fe)
}

func TestPumpRewindsFromLargeLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useEngineReadPath(t)
		cfg := *gc()
		cfg.ReadAheadBudget = 3 * gb
		globalConfig.Store(&cfg)
		h, ps := pumpHandle("/test/rewind.mkv", 10*gb)
		const landing = 1 * gb
		h.lastOff = landing + 5*gb/2
		h.isPrimaryHandle.Store(true)
		registerHandle(t, h)
		registerPump(t, h.path, true)
		app.activePumps.Store(h.path, ps)
		chunk := cfg.ReadAheadBase
		parked := h.lastOff + pumpLeadLimit(cfg.ReadAheadBudget, chunk) + chunk
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		rd := &fakeReader{readFn: func(_ int, p []byte, _ int64) (int, error) {
			cancel()
			return len(p), nil
		}}
		go h.nativePump(ctx, rd, parked, ps)
		synctest.Wait()
		if ps.pumpOff.Load() != parked || len(rd.readCalls()) != 0 {
			t.Fatal("pump did not park at its healthy lead")
		}
		atomic.StoreInt64(&h.lastOff, landing)
		<-ctx.Done()
		synctest.Wait()
		if calls := rd.readCalls(); len(calls) != 1 || calls[0].off != landing {
			t.Fatalf("first fetch after a 2.5 GiB rewind with 3 GiB budget: %v", calls)
		}
	})
}

func TestPumpStrandedLargeShareBoundary(t *testing.T) {
	const player = 1 * gb
	if pumpStrandedAhead(player+5*gb, player, 3*gb) || !pumpStrandedAhead(player+5*gb+1, player, 3*gb) {
		t.Fatal("3 GiB share must allow exactly 2 GiB beyond the share")
	}
	if pumpStrandedAhead(math.MaxInt64, player, math.MaxInt64) ||
		pumpStrandedAhead(math.MaxInt64, math.MaxInt64-gb, 3*gb) {
		t.Fatal("large offset or share overflowed the reverse seek threshold")
	}
}

func TestRollingLandingRequiresWholeChunk(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, gap := range []int64{0, 1} {
			t.Run(fmt.Sprintf("resume=%t/gap=%d", resume, gap), func(t *testing.T) {
				fe, h, _ := rollingPlayback(t)
				chunk := raCache.ChunkSize(h.path)
				const start = 2 * gb
				raCache.Put(h.path, start, start+mb-1, make([]byte, mb))
				rollingDisplaced(h.path, h.ram.Generation(), start+mb+gap, start+chunk)
				if resume {
					h.state.Store(stateWarmup)
					h.lastOff = -1
				} else {
					h.nativeReader = &fakeReader{}
				}
				// The requested 4 KiB is cached in either case. A one-byte
				// hole earlier in the aligned landing still needs a fill.
				readBytes(t, h, 4096, start+2*mb)
				waitUntil(t, "landing check", flightFree(h.path, start))
				calls := fe.blockCalls()
				if gap == 0 {
					engineQuiet(t, fe)
				} else if len(calls) != 1 || calls[0] != (blockCall{h.hash, h.fileID, start, int(chunk)}) {
					t.Fatalf("incomplete landing fetched %v", calls)
				}
			})
		}
	}
}
