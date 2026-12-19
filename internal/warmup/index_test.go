package warmup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Dezoxy fork: the warmup as an index cache - fixed small windows, tails that survive a
// restart, and nothing on SSD before its pieces verify.

// indexCache sets the package to index mode with 1 MB windows and returns a cache in dir.
func indexCache(t *testing.T, dir string) *DiskWarmupCache {
	t.Helper()
	oldHead, oldTail, oldBoundary, oldPersist, oldVerified, oldFetch := FileSize, TailWarmupSize, headBoundaryChunk, persistTails, RangeVerified, TailFetch
	oldRead := ReadVerified
	ReadVerified = nil
	t.Cleanup(func() {
		ReadVerified = oldRead
		FileSize, TailWarmupSize, headBoundaryChunk, persistTails, RangeVerified, TailFetch = oldHead, oldTail, oldBoundary, oldPersist, oldVerified, oldFetch
	})
	FileSize, TailWarmupSize = 1<<20, 1<<20
	headBoundaryChunk, persistTails, RangeVerified, TailFetch = false, true, nil, nil
	d := &DiskWarmupCache{dir: dir, indexDir: dir, writeCh: make(chan warmupWrite, 32)}
	stopped := make(chan struct{})
	go func() { d.writeWorker(); close(stopped) }()
	// Registered after the restore above, so it runs first: the worker reads the globals.
	t.Cleanup(func() { close(d.writeCh); <-stopped })
	return d
}

func TestLegacyStartupLeavesCatchupScratchNamesAlone(t *testing.T) {
	d := &DiskWarmupCache{dir: t.TempDir()}
	path := filepath.Join(d.dir, fillStagePrefix+"unrelated")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := d.scanAtStart(false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "keep" {
		t.Fatalf("legacy scan touched unrelated file: %q, %v", got, err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestInitDiskWarmupIndexModeIgnoresUseDisk(t *testing.T) {
	defer func() {
		DiskWarmup = nil
		FileSize, TailWarmupSize = 64<<20, 16<<20
		headBoundaryChunk, persistTails = true, false
	}()
	InitDiskWarmup(Options{QuotaGB: 1, Dir: t.TempDir(), HeadMB: 4, TailMB: 6})
	if DiskWarmup == nil {
		t.Fatal("index mode must not depend on UseDisk")
	}
	if FileSize != 4<<20 || TailWarmupSize != 6<<20 || headBoundaryChunk || !persistTails {
		t.Fatalf("head=%d tail=%d boundary=%v persist=%v", FileSize, TailWarmupSize, headBoundaryChunk, persistTails)
	}
}

func TestIndexModeHeadStopsAtTheWindow(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.WriteChunk("h", 1, bytes.Repeat([]byte{7}, 3<<20), 0)
	d.WriteChunk("h", 1, bytes.Repeat([]byte{8}, 1<<20), 1<<20) // starts at the window: dropped
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 1) > 0 })
	time.Sleep(50 * time.Millisecond)
	fi, err := os.Stat(d.filePath("h", 1))
	if err != nil || fi.Size() != 1<<20 {
		t.Fatalf("head file must hold exactly the window, got %v %v", fi, err)
	}
}

func TestTailCoverageSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	const fileSize = 10 << 20
	d := indexCache(t, dir)
	tail := bytes.Repeat([]byte{9}, 1<<20)
	d.WriteTail("h", 2, tail, fileSize-(1<<20), fileSize)
	if !d.TailReady("h", 2) {
		t.Fatal("full tail window written but not ready")
	}

	restarted := &DiskWarmupCache{dir: dir}
	if _, _, _, err := restarted.scanExisting(false); err != nil {
		t.Fatal(err)
	}
	if !restarted.TailReady("h", 2) {
		t.Fatal("tail coverage lost across a restart")
	}
	buf := make([]byte, 4096)
	if n, _ := restarted.ReadTail("h", 2, buf, fileSize-4096, fileSize); n != 4096 || buf[0] != 9 {
		t.Fatalf("restored tail read n=%d first=%d", n, buf[0])
	}

	// A different window size makes the stored coverage meaningless: drop it.
	TailWarmupSize = 2 << 20
	again := &DiskWarmupCache{dir: dir}
	if _, dropped, _, _ := again.scanExisting(false); dropped != 1 || again.TailReady("h", 2) {
		t.Fatalf("tail for another window size kept (dropped=%d)", dropped)
	}
	if _, err := os.Stat(d.tailPath("h", 2) + coverSuffix); !os.IsNotExist(err) {
		t.Fatal("coverage file left behind")
	}
}

func TestPartialTailIsNotReadyAfterRestart(t *testing.T) {
	dir := t.TempDir()
	const fileSize = 10 << 20
	d := indexCache(t, dir)
	d.WriteTail("h", 3, make([]byte, 4096), fileSize-4096, fileSize)

	restarted := &DiskWarmupCache{dir: dir}
	restarted.scanExisting(false)
	if restarted.TailReady("h", 3) {
		t.Fatal("a probe-sized tail must not count as the whole window")
	}
	buf := make([]byte, 4096)
	if n, _ := restarted.ReadTail("h", 3, buf, fileSize-4096, fileSize); n != 4096 {
		t.Fatalf("the covered probe range should still be served, n=%d", n)
	}
	if n, _ := restarted.ReadTail("h", 3, buf, fileSize-8192, fileSize); n != 0 {
		t.Fatalf("an unwritten range was served from a sparse file, n=%d", n)
	}
}

func TestUnverifiedBlocksWaitForTheirPieces(t *testing.T) {
	d := indexCache(t, t.TempDir())
	oldPoll, oldMax := verifyPollInterval, verifyWaitMax
	defer func() { verifyPollInterval, verifyWaitMax = oldPoll, oldMax }()
	verifyPollInterval, verifyWaitMax = 10*time.Millisecond, time.Second

	var ok, requested atomic.Bool
	RangeVerified = func(string, int, int64, int64) bool { return ok.Load() }
	RequestPieces = func(string, int, int64, int64) { requested.Store(true) }
	defer func() { RequestPieces = nil }()
	// The piece is re-downloaded after a failed hash: the verified bytes are 2s, the
	// copy the read handed out was 1s. The cache must hold the verified bytes.
	ReadVerified = func(_ string, _ int, _ int64, buf []byte) bool {
		for i := range buf {
			buf[i] = 2
		}
		return true
	}
	d.WriteChunk("h", 4, bytes.Repeat([]byte{1}, 1<<20), 0)
	time.Sleep(50 * time.Millisecond)
	if d.GetAvailableRange("h", 4) != 0 {
		t.Fatal("unverified head written to SSD")
	}
	waitFor(t, "whole pieces requested", requested.Load)
	ok.Store(true)
	waitFor(t, "verified head write", func() bool {
		d.sizeCache.Delete(d.filePath("h", 4))
		d.missing.Delete(d.filePath("h", 4))
		return d.GetAvailableRange("h", 4) == 1<<20
	})
	buf := make([]byte, 16)
	if n, _ := d.ReadAt("h", 4, buf, 0); n != 16 || buf[0] != 2 {
		t.Fatalf("cache holds the pre-verification copy (n=%d first=%d)", n, buf[0])
	}
}

func TestWaiterDoesNotResurrectARemovedFile(t *testing.T) {
	d := indexCache(t, t.TempDir())
	oldPoll, oldMax := verifyPollInterval, verifyWaitMax
	defer func() { verifyPollInterval, verifyWaitMax = oldPoll, oldMax }()
	verifyPollInterval, verifyWaitMax = 10*time.Millisecond, time.Second

	var ok atomic.Bool
	RangeVerified = func(string, int, int64, int64) bool { return ok.Load() }
	ReadVerified = func(_ string, _ int, _ int64, buf []byte) bool { return true }
	const fileSize = 10 << 20
	d.WriteTail("h", 6, make([]byte, 4096), fileSize-4096, fileSize)
	d.RemoveHash("h")
	ok.Store(true)
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(d.tailPath("h", 6)); !os.IsNotExist(err) {
		t.Fatal("a waiter recreated a removed tail file")
	}
}

func TestBlocksThatNeverVerifyAreDropped(t *testing.T) {
	d := indexCache(t, t.TempDir())
	oldPoll, oldMax := verifyPollInterval, verifyWaitMax
	defer func() { verifyPollInterval, verifyWaitMax = oldPoll, oldMax }()
	verifyPollInterval, verifyWaitMax = 5*time.Millisecond, 30*time.Millisecond

	RangeVerified = func(string, int, int64, int64) bool { return false }
	ReadVerified = func(string, int, int64, []byte) bool { t.Error("read before verification"); return false }
	before := UnverifiedDrops()
	const fileSize = 10 << 20
	d.WriteTail("h", 5, make([]byte, 4096), fileSize-4096, fileSize)
	waitFor(t, "drop", func() bool { return UnverifiedDrops() == before+1 })
	if _, err := os.Stat(d.tailPath("h", 5)); !os.IsNotExist(err) {
		t.Fatal("unverified tail reached the SSD")
	}
}

func TestIndexTailFillWaitsAndWritesTheWholeWindow(t *testing.T) {
	d := indexCache(t, t.TempDir())
	oldPoll := verifyPollInterval
	defer func() { verifyPollInterval = oldPoll; RequestPieces = nil }()
	verifyPollInterval = 5 * time.Millisecond

	const fileSize = 10 << 20
	var ok atomic.Bool
	var reqOff, reqLen atomic.Int64
	RangeVerified = func(string, int, int64, int64) bool { return ok.Load() }
	RequestPieces = func(_ string, _ int, off, n int64) { reqOff.Store(off); reqLen.Store(n) }
	ReadVerified = func(_ string, _ int, _ int64, buf []byte) bool {
		for i := range buf {
			buf[i] = 3
		}
		return true
	}
	d.EnsureTail("h", 7, fileSize)
	waitFor(t, "piece request", func() bool { return reqLen.Load() > 0 })
	if reqOff.Load() != fileSize-(1<<20) || reqLen.Load() != 1<<20 {
		t.Fatalf("requested %d+%d, want the whole tail window", reqOff.Load(), reqLen.Load())
	}
	time.Sleep(30 * time.Millisecond)
	if d.TailReady("h", 7) {
		t.Fatal("tail written before its pieces verified")
	}
	ok.Store(true)
	waitFor(t, "tail ready", func() bool { return d.TailReady("h", 7) })
	waitFor(t, "fill finished", func() bool { return !d.tailFillRunning("h", 7) })
	buf := make([]byte, 8)
	if n, _ := d.ReadTail("h", 7, buf, fileSize-8, fileSize); n != 8 || buf[0] != 3 {
		t.Fatalf("tail read n=%d first=%d", n, buf[0])
	}
}

// A late responsive read can overlap a known-good prefix and extend the
// window. Checking completion now cannot vouch for a pre-repair buffer.
func TestRepairedBytesReachBothWindows(t *testing.T) {
	d := indexCache(t, t.TempDir())
	const size = 10<<20 + 173
	const prefix, overlap, end = 8192, 4123, 16739
	tail := TailStart(size)
	want := func(off int64, n int) []byte {
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = byte((off + int64(i)) % 251)
		}
		return buf
	}
	RangeVerified = func(string, int, int64, int64) bool { return true }
	fail := false
	ReadVerified = func(hash string, id int, off int64, buf []byte) bool {
		if id == 9 {
			return true // head write barrier
		}
		if hash != "h" || id != 8 {
			t.Fatalf("wrong file %q %d", hash, id)
		}
		if fail {
			clear(buf)
			return false
		}
		copy(buf, want(off, len(buf)))
		return true
	}

	d.WriteChunk("h", 8, want(0, prefix), 0)
	d.WriteTail("h", 8, want(tail, prefix), tail, size)
	waitFor(t, "verified prefix", func() bool { return d.GetAvailableRange("h", 8) == prefix })
	check := func(n int) {
		t.Helper()
		buf := make([]byte, n+1)
		if got, _ := d.ReadAt("h", 8, buf, 0); got != n || !bytes.Equal(buf[:n], want(0, n)) {
			t.Errorf("head differs from repaired range [0,%d), got %d bytes", n, got)
		}
		if got, _ := d.ReadTail("h", 8, buf[:n], tail, size); got != n || !bytes.Equal(buf[:n], want(tail, n)) {
			t.Errorf("tail differs from repaired range [%d,%d), got %d bytes", tail, tail+int64(n), got)
		}
		if got, _ := d.ReadTail("h", 8, buf[:1], tail+int64(n), size); got != 0 {
			t.Error("tail coverage extends beyond verified data")
		}
	}
	stale := bytes.Repeat([]byte{0xff}, end-overlap)
	late := func() {
		d.WriteChunk("h", 8, stale, overlap)
		d.WriteTail("h", 8, stale, tail+overlap, size)
	}
	fail = true
	late()
	// A later head on the same worker is a barrier for the failed write.
	d.WriteChunk("h", 9, []byte{1}, 0)
	waitFor(t, "head write barrier", func() bool { return d.GetAvailableRange("h", 9) == 1 })
	check(prefix)
	fail = false
	late()
	waitFor(t, "repaired head", func() bool { return d.GetAvailableRange("h", 8) == end })
	check(end)
	if !bytes.Equal(stale, bytes.Repeat([]byte{0xff}, len(stale))) {
		t.Error("changed the caller's responsive read buffer")
	}
}

// Without a warmup_dir the daemon never wires RangeVerified, so the gate is open: every
// block is written as handed over, verified or not, head and tail alike. The cache here
// comes from indexCache (index-mode window sizes, RangeVerified nil), not from a legacy
// InitDiskWarmup: the gate is the only difference the test depends on.
func TestLegacyModeWritesUnverifiedBytesToday(t *testing.T) {
	d := indexCache(t, t.TempDir())
	if RangeVerified != nil {
		t.Fatal("legacy mode is RangeVerified == nil")
	}
	var refetches atomic.Int32
	TailFetch = func(string, int, int64, []byte) (int, error) { refetches.Add(1); return 0, nil }

	const fileSize = 10 << 20
	d.WriteChunk("h", 9, bytes.Repeat([]byte{1}, 1<<20), 0)
	d.WriteTail("h", 9, bytes.Repeat([]byte{1}, 1<<20), fileSize-(1<<20), fileSize)
	waitFor(t, "unverified head write", func() bool { return d.GetAvailableRange("h", 9) == 1<<20 })
	if !d.TailReady("h", 9) {
		t.Fatal("legacy tail not written")
	}

	buf := make([]byte, 16)
	if n, _ := d.ReadAt("h", 9, buf, 0); n != 16 || buf[0] != 1 {
		t.Fatalf("head read n=%d first=%d", n, buf[0])
	}
	if n, _ := d.ReadTail("h", 9, buf, fileSize-16, fileSize); n != 16 || buf[0] != 1 {
		t.Fatalf("tail read n=%d first=%d", n, buf[0])
	}
	if refetches.Load() != 0 {
		t.Fatalf("legacy mode fetched %d times", refetches.Load())
	}
}

func TestColdPolicySkipsNewQueuedAndRunningTailFills(t *testing.T) {
	d := indexCache(t, t.TempDir())
	oldPoll, oldRequest := verifyPollInterval, RequestPieces
	defer func() { verifyPollInterval, RequestPieces = oldPoll, oldRequest }()
	verifyPollInterval = 5 * time.Millisecond
	running, stopRunning := context.WithCancel(context.Background())
	queued, stopQueued := context.WithCancel(context.Background())
	cold, stopCold := context.WithCancel(context.Background())
	stopCold()
	d.tailContext = func(hash string) context.Context {
		switch hash {
		case "running":
			return running
		case "queued":
			return queued
		case "cold":
			return cold
		default:
			return context.Background()
		}
	}
	const fileSize = 10 << 20
	started := make(chan struct{})
	var requests, fetches atomic.Int64
	RequestPieces = func(hash string, _ int, _, _ int64) {
		requests.Add(1)
		if hash == "running" {
			close(started)
		}
	}
	RangeVerified = func(hash string, _ int, _, _ int64) bool { return hash == "normal" }
	ReadVerified = func(_ string, _ int, _ int64, buf []byte) bool {
		fetches.Add(1)
		return true
	}
	d.EnsureTail("running", 1, fileSize)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first fill did not request pieces")
	}
	d.EnsureTail("queued", 1, fileSize)
	d.EnsureTail("cold", 1, fileSize)
	d.EnsureTail("normal", 1, fileSize)
	stopQueued()
	stopRunning()
	waitFor(t, "normal tail fill", func() bool { return !d.tailFillRunning("normal", 1) })
	if !d.TailReady("normal", 1) || requests.Load() != 2 || fetches.Load() != 1 {
		t.Fatalf("normal ready=%v requests=%d fetches=%d", d.TailReady("normal", 1), requests.Load(), fetches.Load())
	}
}
