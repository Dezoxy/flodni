package daemon

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/warmup"

	"github.com/anacrolix/torrent/metainfo"
)

// watchPath registers a path as the open file (hash, fileID), as Open does.
func watchPath(t *testing.T, path, hash string, fileID int, size int64) {
	t.Helper()
	notePathFile(path, hash, fileID)
	t.Cleanup(func() { forgetPathFiles(path) })
}

// stubSpans replaces the engine's mapping of a torrent range to file ranges.
func stubSpans(t *testing.T, fn func(hash string, off, n int64) []torr.FileSpan) {
	t.Helper()
	old := pieceSpansFor
	pieceSpansFor = fn
	t.Cleanup(func() { pieceSpansFor = old })
}

type dropTimer struct {
	d time.Duration
	f func()
}

// dropTimers records the delayed drops instead of waiting for them.
type dropTimers struct {
	mu    sync.Mutex
	timer []dropTimer
}

func stubDropTimer(t *testing.T) *dropTimers {
	t.Helper()
	rec := &dropTimers{}
	old := pieceDropAfter
	pieceDropAfter = func(d time.Duration, f func()) {
		rec.mu.Lock()
		rec.timer = append(rec.timer, dropTimer{d, f})
		rec.mu.Unlock()
	}
	t.Cleanup(func() { pieceDropAfter = old })
	return rec
}

func (r *dropTimers) scheduled() []dropTimer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]dropTimer(nil), r.timer...)
}

func (r *dropTimers) discard() {
	r.mu.Lock()
	r.timer = nil
	r.mu.Unlock()
}

func (r *dropTimers) fire() {
	for _, tm := range r.scheduled() {
		tm.f()
	}
	r.discard()
}

const dropChunk = 4 << 20 // the read-ahead chunk size of useEngineReadPath

func putChunk(path string, off int64) {
	raCache.Put(path, off, off+dropChunk-1, bytes.Repeat([]byte{0xEE}, dropChunk))
}

// A piece across the boundary of two files is two ranges: each file's paths lose the chunks
// the failed bytes touch, the paths of other files and of other torrents are left alone, and
// the drop runs a second time after the settle delay to catch a fetch that landed late.
func TestPieceDropSplitsABoundaryPieceAcrossTwoFilesAndDropsTwice(t *testing.T) {
	useEngineReadPath(t)
	const hash = "0123456789abcdef0123456789abcdef01234567"
	const other = "ffffffffffffffffffffffffffffffffffffffff"
	watchPath(t, "/m/a.mkv", hash, 3, 100*mb)
	watchPath(t, "/m/b.mkv", hash, 4, 90*mb)
	watchPath(t, "/m/c.mkv", hash, 5, 80*mb)   // same torrent, another file
	watchPath(t, "/m/d.mkv", other, 3, 100*mb) // same file id, another torrent
	spans := []torr.FileSpan{
		{FileID: 3, Lo: 99 * mb, Hi: 100 * mb, Size: 100 * mb}, // the last MiB of a
		{FileID: 4, Lo: 0, Hi: mb, Size: 90 * mb},              // the first MiB of b
	}
	var asked [][3]any
	stubSpans(t, func(h string, off, n int64) []torr.FileSpan {
		asked = append(asked, [3]any{h, off, n})
		return spans
	})
	timers := stubDropTimer(t)

	chunkA := (99 * mb / dropChunk) * dropChunk // the chunk holding a's last MiB
	putChunk("/m/a.mkv", chunkA)
	putChunk("/m/a.mkv", 0) // far from the failure
	putChunk("/m/b.mkv", 0)
	putChunk("/m/c.mkv", 0)
	putChunk("/m/d.mkv", chunkA)
	pump := &fakeReader{}
	app.activePumps.Store("/m/a.mkv", &NativePumpState{reader: pump, path: "/m/a.mkv"})
	t.Cleanup(func() { app.activePumps.Delete("/m/a.mkv") })

	onPieceHashFailed(metainfo.NewHashFromHex(hash), 199*mb, 2*mb)

	if len(asked) != 1 || asked[0] != [3]any{hash, 199 * mb, 2 * mb} {
		t.Fatalf("the engine was asked %v, want one lookup of the torrent range", asked)
	}
	for _, tc := range []struct {
		path string
		off  int64
		want bool
	}{
		{"/m/a.mkv", chunkA, false}, {"/m/a.mkv", 0, true}, {"/m/b.mkv", 0, false},
		{"/m/c.mkv", 0, true}, {"/m/d.mkv", chunkA, true},
	} {
		if got := raCache.Exists(tc.path, tc.off); got != tc.want {
			t.Errorf("after the first drop: Exists(%s, %d) = %v, want %v", tc.path, tc.off, got, tc.want)
		}
	}
	// The pump reads of the failed ranges are told, with the engine's own ids and the hash.
	if got := pump.invalidateCalls(); len(got) != 2 ||
		got[0] != (invalidateCall{hash, 3, 99 * mb, 100 * mb}) || got[1] != (invalidateCall{hash, 4, 0, mb}) {
		t.Errorf("pump reader invalidations = %+v", got)
	}

	// One more drop, after the fetch bound plus a margin, with a late chunk put back.
	sched := timers.scheduled()
	if len(sched) != 1 || sched[0].d != native.FetchBlockTimeout()+500*time.Millisecond {
		t.Fatalf("delayed drops = %+v, want one after the fetch timeout plus 500ms", sched)
	}
	putChunk("/m/a.mkv", chunkA) // a FetchBlock that landed after the first drop
	putChunk("/m/b.mkv", 0)
	timers.fire()
	if raCache.Exists("/m/a.mkv", chunkA) || raCache.Exists("/m/b.mkv", 0) {
		t.Error("the late chunks survived the second drop")
	}
	if !raCache.Exists("/m/c.mkv", 0) || !raCache.Exists("/m/d.mkv", chunkA) {
		t.Error("the second drop took chunks of paths it does not concern")
	}
	// The second drop does not abort reads again: they are the retries of the first.
	if got := pump.invalidateCalls(); len(got) != 2 {
		t.Errorf("the second drop invalidated again: %+v", got)
	}
}

func TestPieceDropOfAnUnloadedTorrentDoesNothing(t *testing.T) {
	useEngineReadPath(t)
	const hash = "0123456789abcdef0123456789abcdef01234567"
	watchPath(t, "/m/a.mkv", hash, 3, 100*mb)
	putChunk("/m/a.mkv", 0)
	stubSpans(t, func(string, int64, int64) []torr.FileSpan { return nil })
	timers := stubDropTimer(t)
	pump := &fakeReader{}
	app.activePumps.Store("/m/a.mkv", &NativePumpState{reader: pump, path: "/m/a.mkv"})
	t.Cleanup(func() { app.activePumps.Delete("/m/a.mkv") })

	onPieceHashFailed(metainfo.NewHashFromHex(hash), 0, mb)

	if !raCache.Exists("/m/a.mkv", 0) || len(pump.invalidateCalls()) != 0 || len(timers.scheduled()) != 0 {
		t.Fatal("a torrent that is not loaded must drop and abort nothing")
	}
}

// The SSD is cut only where nothing verified its bytes. In index mode (RangeVerified wired)
// it holds the one good copy and a failed refetch must not take it.
func TestPieceDropCutsTheSSDInLegacyModeOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gate     func(string, int, int64, int64) bool
		wantHead int64
	}{
		{"legacy mode (no gate)", nil, 2 * mb},
		{"index mode (gate wired)", func(string, int, int64, int64) bool { return true }, 4 * mb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useEngineReadPath(t)
			hash := useDiskWarmup(t)
			old := warmup.RangeVerified
			useRepairedBytes(t)
			warmup.RangeVerified = tc.gate
			t.Cleanup(func() { warmup.RangeVerified = old })
			const path = "/m/ssd.mkv"
			watchPath(t, path, hash, 3, 100*mb)
			stubSpans(t, func(string, int64, int64) []torr.FileSpan {
				return []torr.FileSpan{{FileID: 3, Lo: 2 * mb, Hi: 3 * mb, Size: 100 * mb}}
			})
			timers := stubDropTimer(t)
			warmup.DiskWarmup.WriteChunk(hash, 3, wantPattern(4<<20, 0), 0)
			waitUntil(t, "the head file", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) == 4*mb })

			onPieceHashFailed(metainfo.NewHashFromHex(hash), 2*mb, mb)
			if got := warmup.DiskWarmup.GetAvailableRange(hash, 3); got != tc.wantHead {
				t.Fatalf("the head covers %d bytes after the drop, want %d", got, tc.wantHead)
			}

			// A write that was queued before the failure lands after the first drop; the
			// second one takes it away again in legacy mode, and index mode keeps its head.
			warmup.DiskWarmup.WriteChunk(hash, 3, wantPattern(1<<20, 2*mb), 2*mb)
			waitUntil(t, "the late write", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) >= 3*mb })
			timers.fire()
			if got := warmup.DiskWarmup.GetAvailableRange(hash, 3); got != tc.wantHead {
				t.Fatalf("the head covers %d bytes after the second drop, want %d", got, tc.wantHead)
			}
		})
	}
}

// The delay a late fetch is waited for is the engine's own bound, not a copy of its number.
func TestPieceDropDelayFollowsTheFetchTimeout(t *testing.T) {
	if got, want := pieceDropDelay(), native.FetchBlockTimeout()+500*time.Millisecond; got != want {
		t.Fatalf("pieceDropDelay() = %v, want %v", got, want)
	}
	if native.FetchBlockTimeout() <= 0 {
		t.Fatal("the fetch timeout is not positive")
	}
}

// A handle whose hash resolves late (Open found no metadata; the pump resolves it) has no
// tailFillTargets entry, and its chunks sit in the read-ahead cache under its path all the
// same. The drop must find them.
func TestPieceDropReachesAPumpWhoseHashResolvedLate(t *testing.T) {
	useEngineReadPath(t)
	const hash = "0123456789abcdef0123456789abcdef01234567"
	const path = "/m/late.mkv"
	const size = 10 * mb
	prev := engineFileList
	engineFileList = func(string) []library.TorrentFile {
		return []library.TorrentFile{{Index: 3, Path: "late.mkv", Length: size}}
	}
	t.Cleanup(func() { engineFileList = prev })

	h, ps := pumpHandle(path, size)
	h.hash, h.fileID = "", 0 // Open did not resolve it
	h.url = "http://engine/stream?link=" + hash + "&index=3"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rd := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
		cancel() // one chunk is enough
		fillPattern(p, off)
		return len(p), nil
	}}
	takeSlot(h)
	h.nativePump(ctx, rd, 0, ps)
	if h.hash != hash || h.fileID != 3 {
		t.Fatalf("setup: the pump resolved (%q, %d)", h.hash, h.fileID)
	}
	if _, ok := tailFillTargets.Load(path); ok {
		t.Fatal("setup: the late path has a tailFillTargets entry; this test is about the one that has none")
	}
	if !raCache.Exists(path, 0) {
		t.Fatal("setup: the pump cached nothing")
	}
	t.Cleanup(func() { forgetPathFiles(path) })

	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 3, Lo: 0, Hi: mb, Size: size}}
	})
	stubDropTimer(t)
	onPieceHashFailed(metainfo.NewHashFromHex(hash), 0, mb)

	if raCache.Exists(path, 0) {
		t.Fatal("the chunk of a late-resolved path survived the hash failure")
	}
}

// The registry holds a path once however often a handle names it, and unlink forgets it.
func TestPathFileRegistryIsBoundedAndForgotten(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	count := func() (n int) {
		openPathFiles.Range(func(k, _ any) bool {
			if k.(pathFile).path == "/m/reg.mkv" {
				n++
			}
			return true
		})
		return n
	}
	notePathFile("/m/reg.mkv", hash, 3)
	notePathFile("/m/reg.mkv", hash, 3)
	notePathFile("/m/reg.mkv", hash, 4) // the stub now resolves to another file
	if count() != 2 {
		t.Fatalf("registry holds %d entries for the path, want 2", count())
	}
	forgetPathFiles("/m/reg.mkv")
	forgetPathFiles("/m/never-seen.mkv")
	if count() != 0 {
		t.Fatal("unlink left entries behind")
	}
}
