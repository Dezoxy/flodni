package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/promtext"
)

// Tests that exercise individual chunks take the same snapshot as the pump loop.
func (h *MkvHandle) nativePumpChunk(r streamReader, offset, chunkSize, playerOff int64) (bool, int64) {
	b := currentPumpBudget(h.path)
	playing, share := b.playing, b.share(gc().ReadAheadBudget, chunkSize)
	return h.pumpChunkWithBudget(r, offset, chunkSize, playerOff, playing, share, h.ram)
}

func budgetReader(t *testing.T, path string, off, size int64) *MkvHandle {
	t.Helper()
	h := engineHandle(path, size)
	h.isPrimaryHandle.Store(true)
	h.lastOff = off
	registerHandle(t, h)
	return h
}

func checkBudgetGauges(t *testing.T, pumps, reserved, limit int64) {
	t.Helper()
	var w promtext.Writer
	collectReadAheadProm(&w)
	for name, want := range map[string]int64{
		"flodni_playing_pumps":            pumps,
		"flodni_readahead_reserved_bytes": reserved,
		"flodni_pump_lead_limit_bytes":    limit,
	} {
		if line := fmt.Sprintf("%s %d\n", name, want); !strings.Contains(string(w.Bytes()), line) {
			t.Errorf("missing %q in metrics:\n%s", line, w.Bytes())
		}
	}
}

func TestPumpBudgetEOFHandoff(t *testing.T) {
	useEngineReadPath(t) // 64 MiB with 4 MiB chunks
	const chunk = 4 * mb
	a := budgetReader(t, "/test/continuing.mkv", 0, gb)
	b := budgetReader(t, "/test/ending.mkv", 8*mb, 24*mb)
	registerPump(t, a.path, true)
	registerPump(t, b.path, true)
	buf := make([]byte, chunk)
	for off := b.followOff(); off < b.size; off += chunk {
		raCache.Put(b.path, off, off+chunk-1, buf)
	}
	checkBudgetGauges(t, 2, 0, 20*mb)
	b.lastActivityTime = time.Now()
	takeSlot(b)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b.nativePump(ctx, &fakeReader{}, b.size, pumpStateFor(b.path))
	if ctx.Err() != nil || pumpStateFor(b.path) != nil {
		t.Fatal("pump did not exit at EOF")
	}
	checkBudgetGauges(t, 1, 16*mb, 36*mb)
	rd := &fakeReader{}
	if stop, next := a.nativePumpChunk(rd, 40*mb, chunk, 0); stop || next != 40*mb || len(rd.readCalls()) != 0 {
		t.Fatalf("pump fetched beyond its share after EOF, next=%d", next)
	}
	atomic.StoreInt64(&b.lastOff, 12*mb)
	checkBudgetGauges(t, 1, 12*mb, 40*mb)
	if stop, next := a.nativePumpChunk(rd, 40*mb, chunk, 0); stop || next != 44*mb || len(rd.readCalls()) != 1 {
		t.Fatalf("consumed chunk did not free the pump's lead, next=%d", next)
	}
	atomic.StoreInt64(&b.lastOff, b.size)
	checkBudgetGauges(t, 1, 0, 52*mb)
}

func TestPumpBudgetPrimaryPaths(t *testing.T) {
	useEngineReadPath(t)
	cfg := *gc()
	cfg.ReadAheadBudget = 128 * mb
	globalConfig.Store(&cfg)
	const p = "/test/primaries.mkv"
	a := budgetReader(t, p, 2*mb, 10*mb)
	b := budgetReader(t, p, 8*mb, a.size)
	probe := budgetReader(t, p, 0, a.size)
	probe.isPrimaryHandle.Store(false)
	for _, off := range []int64{0, 4 * mb, 8 * mb} {
		raCache.Put(p, off, off+mb-1, make([]byte, mb))
	}
	checkBudgetGauges(t, 0, 0, 116*mb) // scan
	ps := &PlaybackState{Path: p, IsHealthy: true}
	app.playbackRegistry.Store(p, ps)
	checkBudgetGauges(t, 0, 2*mb, 114*mb)
	registerPump(t, "/test/first.mkv", true)
	registerPump(t, "/test/second.mkv", true)
	checkBudgetGauges(t, 2, 2*mb, 51*mb)
	ps.IsHealthy = false
	checkBudgetGauges(t, 2, 0, 52*mb)
	ps.LastSeekOff, ps.ReadCount, ps.LastReadAt = 4*mb, 3, time.Now()
	checkBudgetGauges(t, 2, 2*mb, 51*mb) // inferred
	atomic.StoreInt64(&a.lastOff, 9*mb)
	checkBudgetGauges(t, 2, mb, 52*mb-mb/2)
	a.tailHold.Store(2 * mb)
	checkBudgetGauges(t, 2, 2*mb, 51*mb)
	a.released.Store(true)
	checkBudgetGauges(t, 2, mb, 52*mb-mb/2)
	b.released.Store(true)
	checkBudgetGauges(t, 2, 0, 52*mb)
}

func TestPumpBudgetWatchdogExcludesOwnTail(t *testing.T) {
	useEngineReadPath(t)
	a := budgetReader(t, "/test/watch-1.mkv", 0, 56*mb)
	b := budgetReader(t, "/test/watch-2.mkv", 0, 4*mb)
	for _, h := range []*MkvHandle{a, b} {
		app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, IsHealthy: true})
		raCache.Put(h.path, 0, 4*mb-1, make([]byte, 4*mb))
	}
	// A filled to EOF when it was alone. B's 4 MiB brings the prospective
	// lead down to 48 MiB, short of A's last chunk at 52 MiB.
	buf := make([]byte, 4*mb)
	for off := 4 * mb; off < a.size; off += 4 * mb {
		raCache.Put(a.path, off, off+4*mb-1, buf)
	}
	if got := playingWithoutPump(); len(got) != 0 {
		t.Fatalf("watchdog would restart a fully cached tail: %v", got)
	}
	raCache.Drop(a.path, 28*mb, 32*mb)
	if got := playingWithoutPump(); len(got) != 1 || got[a.path] != a {
		t.Fatalf("watchdog should detect the gap on A, got %v", got)
	}
	b.released.Store(true)
	if got := playingWithoutPump(); len(got) != 0 {
		t.Fatalf("watchdog counted A's own bytes against it: %v", got)
	}
}

func TestPumpBudgetProgressFloor(t *testing.T) {
	useEngineReadPath(t)
	const chunk = 4 * mb
	a := budgetReader(t, "/test/progress.mkv", 0, gb)
	registerPump(t, a.path, true)
	b := budgetReader(t, "/test/full.mkv", 0, 64*mb)
	app.playbackRegistry.Store(b.path, &PlaybackState{Path: b.path, IsHealthy: true})
	buf := make([]byte, chunk)
	for off := int64(0); off < b.size; off += chunk {
		raCache.Put(b.path, off, off+chunk-1, buf)
	}
	checkBudgetGauges(t, 1, 64*mb, 20*mb)
	budget := currentPumpBudget(a.path)
	share := budget.share(64*mb, chunk)
	if share != 32*mb || !pumpUnderPressure(6*mb, share) || pumpUnderPressure(7*mb, share) {
		t.Fatalf("playback pressure must follow 20%% of the remaining pump's share, got share=%d", share)
	}
	if budget.share(64*mb, 24*mb) != 48*mb || budget.share(8*mb, chunk) != 8*mb {
		t.Fatal("progress floor must allow two chunks, up to the configured budget")
	}
	rd := &fakeReader{}
	if _, next := a.nativePumpChunk(rd, 24*mb, chunk, 0); next != 24*mb || len(rd.readCalls()) != 0 {
		t.Fatal("pump exceeded the progress floor")
	}
	if _, next := a.nativePumpChunk(rd, 20*mb, chunk, 0); next != 24*mb || len(rd.readCalls()) != 1 {
		t.Fatal("pump could not make progress at the floor")
	}
}

func TestPumpBudgetConcurrentEOF(t *testing.T) {
	useEngineReadPath(t)
	const path = "/test/concurrent.mkv"
	h := budgetReader(t, path, 0, 4*mb)
	registerPump(t, path, true)
	ps := &NativePumpState{path: path}
	buf := make([]byte, 1024)
	raCache.Put(path, 0, 1023, buf)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 500 {
			app.activePumps.Delete(path)
			atomic.StoreInt64(&h.lastOff, 512)
			raCache.Put(path, 0, 1023, buf)
			app.activePumps.Store(path, ps)
			atomic.StoreInt64(&h.lastOff, 0)
		}
	})
	defer wg.Wait()
	for range 500 {
		b := currentPumpBudget("")
		if b.playing*1024+b.reserved != 1024 {
			t.Fatalf("expected a pump or one retained chunk, got %+v", b)
		}
	}
}

func TestPumpBudgetReanchor(t *testing.T) {
	const player = 100 * mb
	for _, tc := range []struct {
		name        string
		start, size int64
	}{
		{"stranded", player + 100*mb, gb},       // past twice 48 MiB but within twice 64 MiB
		{"EOF", player + 44*mb, player + 44*mb}, // last chunk starts 40 MiB ahead, beyond the 36 MiB cap
	} {
		t.Run(tc.name, func(t *testing.T) {
			useEngineReadPath(t)
			a := budgetReader(t, "/test/reanchor.mkv", player, tc.size)
			a.lastActivityTime = time.Now()
			registerPump(t, a.path, true)
			b := budgetReader(t, "/test/tail.mkv", 0, 16*mb)
			app.playbackRegistry.Store(b.path, &PlaybackState{Path: b.path, IsHealthy: true})
			buf := make([]byte, 4*mb)
			for off := int64(0); off < b.size; off += 4 * mb {
				raCache.Put(b.path, off, off+4*mb-1, buf)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			rd := &fakeReader{readFn: func(_ int, p []byte, _ int64) (int, error) {
				cancel()
				return len(p), nil
			}}
			takeSlot(a)
			a.nativePump(ctx, rd, tc.start, pumpStateFor(a.path))
			if calls := rd.readCalls(); len(calls) != 1 || calls[0].off != player {
				t.Fatalf("pump did not re-anchor to the player: %+v", calls)
			}
		})
	}
}
