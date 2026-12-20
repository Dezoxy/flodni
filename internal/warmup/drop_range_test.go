package warmup

import (
	"bytes"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// DropRange is the legacy-mode answer to a piece that failed its hash: the SSD there holds
// bytes nothing verified, so what a failed piece covered stops being served. Index mode
// never calls it (its bytes were verified before they were written).

func totalSize(d *DiskWarmupCache) int64 { return atomic.LoadInt64(&d.totalSize) }

func ledgerOf(d *DiskWarmupCache, path string) int64 {
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	return d.ledger[path]
}

func TestDropRangeCutsTheHeadAtTheFailedRange(t *testing.T) {
	d := indexCache(t, t.TempDir())
	const fileSize = 10 << 20
	d.WriteChunk("h", 11, bytes.Repeat([]byte{5}, 1<<20), 0)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 11) == 1<<20 })
	// GetAvailableRange can stat the written head before the worker credits it.
	// Take the baseline under the lock that covers both the write and the credit.
	d.tailMu.Lock()
	before, credited := totalSize(d), d.ledger[d.filePath("h", 11)]
	d.tailMu.Unlock()
	if before < 1<<20 || before != credited {
		t.Fatalf("before DropRange: totalSize %d, ledger %d, want both at least %d and equal", before, credited, 1<<20)
	}

	// The failed piece covers [512K, 768K): the head is dense, so everything from 512K goes.
	headCut, tailDropped := d.DropRange("h", 11, 512<<10, 768<<10, fileSize)
	if headCut != 512<<10 || tailDropped {
		t.Fatalf("DropRange = (%d, %v), want (%d, false)", headCut, tailDropped, 512<<10)
	}
	if got := d.GetAvailableRange("h", 11); got != 512<<10 {
		t.Fatalf("the head reports %d bytes, want %d", got, 512<<10)
	}
	buf := make([]byte, 4096)
	if n, _ := d.ReadAt("h", 11, buf, 600<<10); n != 0 {
		t.Fatalf("bytes inside the failed range are still served (n=%d)", n)
	}
	if n, _ := d.ReadAt("h", 11, buf, 700<<10); n != 0 {
		t.Fatalf("bytes past the failed range are still served (n=%d)", n)
	}
	if n, _ := d.ReadAt("h", 11, buf, 100<<10); n != 4096 || buf[0] != 5 {
		t.Fatalf("the verified-by-position part must stay: n=%d first=%d", n, buf[0])
	}
	if fi, err := os.Stat(d.filePath("h", 11)); err != nil || fi.Size() != 512<<10 {
		t.Fatalf("the file on disk: %v %v, want %d bytes", fi, err, 512<<10)
	}
	if after := totalSize(d); after >= before || after != ledgerOf(d, d.filePath("h", 11)) {
		t.Fatalf("totalSize %d -> %d, ledger %d: the accounting is off", before, after, ledgerOf(d, d.filePath("h", 11)))
	}
}

func TestDropRangeFromTheStartRemovesTheHead(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.WriteChunk("h", 12, bytes.Repeat([]byte{5}, 1<<20), 0)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 12) == 1<<20 })

	if headCut, _ := d.DropRange("h", 12, 0, 4096, 10<<20); headCut != 1<<20 {
		t.Fatalf("cut %d bytes, want the whole head", headCut)
	}
	if d.GetAvailableRange("h", 12) != 0 || d.HeadReady("h", 12) {
		t.Fatal("a head cut at 0 must not count as warm")
	}
	if _, err := os.Stat(d.filePath("h", 12)); !os.IsNotExist(err) {
		t.Fatal("the file stayed behind")
	}
	if got := totalSize(d); got != 0 {
		t.Fatalf("totalSize = %d after the only file went", got)
	}
	// The next write starts the head afresh.
	d.WriteChunk("h", 12, bytes.Repeat([]byte{6}, 1<<20), 0)
	waitFor(t, "rewrite", func() bool { return d.GetAvailableRange("h", 12) == 1<<20 })
}

func TestDropRangeBeyondTheHeadKeepsTheHead(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.WriteChunk("h", 13, bytes.Repeat([]byte{5}, 1<<20), 0)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 13) == 1<<20 })

	if headCut, tailDropped := d.DropRange("h", 13, 4<<20, 5<<20, 10<<20); headCut != 0 || tailDropped {
		t.Fatalf("DropRange = (%d, %v) for a range past the head and before the tail", headCut, tailDropped)
	}
	if d.GetAvailableRange("h", 13) != 1<<20 {
		t.Fatal("the head shrank for a range it does not cover")
	}
	if headCut, _ := d.DropRange("h", 13, 1<<20, 2<<20, 10<<20); headCut != 0 {
		t.Fatalf("a range starting exactly at the head's end cut %d bytes", headCut)
	}
	if headCut, _ := d.DropRange("nothing", 99, 0, 4096, 10<<20); headCut != 0 {
		t.Fatal("a file with no head was cut")
	}
}

func TestDropRangeStopsServingAnOverlappingTail(t *testing.T) {
	d := indexCache(t, t.TempDir())
	const fileSize = 10 << 20
	tailStart := fileSize - (1 << 20)
	d.WriteTail("h", 14, bytes.Repeat([]byte{7}, 1<<20), int64(tailStart), fileSize)
	if !d.TailReady("h", 14) {
		t.Fatal("setup: the tail is not ready")
	}
	buf := make([]byte, 16)
	if n, _ := d.ReadTail("h", 14, buf, int64(tailStart), fileSize); n != 16 {
		t.Fatalf("setup: tail read n=%d", n)
	}

	// A failed piece in the middle of the file does not touch the tail.
	if _, dropped := d.DropRange("h", 14, 4<<20, 5<<20, fileSize); dropped || !d.TailReady("h", 14) {
		t.Fatal("a range outside the tail window dropped the tail")
	}
	// One that ends exactly where the window starts does not either.
	if _, dropped := d.DropRange("h", 14, int64(tailStart)-4096, int64(tailStart), fileSize); dropped {
		t.Fatal("a range ending where the tail starts dropped it")
	}
	// One inside the window does.
	before := totalSize(d)
	if _, dropped := d.DropRange("h", 14, int64(tailStart)+4096, int64(tailStart)+8192, fileSize); !dropped {
		t.Fatal("a range inside the tail window left the tail")
	}
	if d.TailReady("h", 14) {
		t.Fatal("the tail still reports ready")
	}
	if n, _ := d.ReadTail("h", 14, buf, int64(tailStart)+4096, fileSize); n != 0 {
		t.Fatalf("the failed range is still served from the tail (n=%d)", n)
	}
	if n, _ := d.ReadTail("h", 14, buf, int64(tailStart), fileSize); n != 0 {
		t.Fatalf("the rest of the tail is served from a file that was dropped (n=%d)", n)
	}
	if _, err := os.Stat(d.tailPath("h", 14)); !os.IsNotExist(err) {
		t.Fatal("the tail file stayed behind")
	}
	if _, err := os.Stat(d.tailPath("h", 14) + coverSuffix); !os.IsNotExist(err) {
		t.Fatal("the coverage file stayed behind")
	}
	if after := totalSize(d); after >= before {
		t.Fatalf("totalSize %d -> %d: the tail's bytes were not given back", before, after)
	}
}

func TestDropRangeIsNilSafe(t *testing.T) {
	var d *DiskWarmupCache
	if headCut, tailDropped := d.DropRange("h", 1, 0, 10, 100); headCut != 0 || tailDropped {
		t.Fatal("a nil cache dropped something")
	}
}

// A hash with a path element names no file of the cache: DropRange refuses it and leaves the
// files of the cache alone, the invalid-hash fallback included.
func TestDropRangeRefusesAHashWithAPathElement(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.processWrite(invalidHashName, 1, make([]byte, 4096), 0)
	before := d.headSize(d.filePath(invalidHashName, 1))
	if before == 0 {
		t.Fatal("setup: no head written")
	}
	for _, h := range []string{"../x", "a/b", `a\b`, ".."} {
		if headCut, tailDropped := d.DropRange(h, 1, 0, 10, 1<<20); headCut != 0 || tailDropped {
			t.Fatalf("hash %q: DropRange = (%d, %v), want nothing dropped", h, headCut, tailDropped)
		}
	}
	if got := d.headSize(d.filePath(invalidHashName, 1)); got != before {
		t.Fatalf("head of the fallback name is %d bytes, want %d", got, before)
	}
}

// A relative cache directory that climbs out of the working directory: the drop touches
// nothing there (it returns before any file operation).
func TestDropRangeRefusesACachePathThatClimbsOut(t *testing.T) {
	d := &DiskWarmupCache{dir: "../flodni-no-such-cache"}
	if headCut, tailDropped := d.DropRange("h", 1, 0, 10, 1<<20); headCut != 0 || tailDropped {
		t.Fatalf("DropRange = (%d, %v), want nothing dropped", headCut, tailDropped)
	}
}

// Legacy mode, end to end for the SSD copy: bytes written with no gate are served until a
// failed piece takes them away (the phase-1 characterization, TestLegacyModeWritesUnverifiedBytesToday,
// shows they get there).
func TestLegacyModeStopsServingAFailedPieceFromTheHeadAndTail(t *testing.T) {
	d := indexCache(t, t.TempDir())
	const fileSize = 10 << 20
	d.WriteChunk("h", 15, bytes.Repeat([]byte{1}, 1<<20), 0)
	d.WriteTail("h", 15, bytes.Repeat([]byte{1}, 1<<20), fileSize-(1<<20), fileSize)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 15) == 1<<20 })
	buf := make([]byte, 16)
	if n, _ := d.ReadAt("h", 15, buf, 0); n != 16 {
		t.Fatalf("setup: head read n=%d", n)
	}

	d.DropRange("h", 15, 256<<10, 512<<10, fileSize)             // a piece in the head
	d.DropRange("h", 15, fileSize-(512<<10), fileSize, fileSize) // a piece in the tail

	if n, _ := d.ReadAt("h", 15, buf, 300<<10); n != 0 {
		t.Fatalf("the head serves the failed piece (n=%d)", n)
	}
	if n, _ := d.ReadTail("h", 15, buf, fileSize-(256<<10), fileSize); n != 0 {
		t.Fatalf("the tail serves the failed piece (n=%d)", n)
	}
}

// A read sizes itself from the head's recorded size and then reads the file. When the file
// shrank in between (a cut by DropRange, here made behind the size entry's back so the
// window is certain) the read comes back short with EOF. A short success is zero-filled by
// FUSE and cached by the kernel: it must be a miss, so the caller goes to the engine.
func TestReadAtThatFindsTheFileShrunkIsAMiss(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.WriteChunk("h", 16, bytes.Repeat([]byte{5}, 1<<20), 0)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 16) == 1<<20 })
	buf := make([]byte, 4096)
	if n, err := d.ReadAt("h", 16, buf, 600<<10); n != 4096 || err != nil {
		t.Fatalf("setup: ReadAt = (%d, %v)", n, err)
	}

	if err := os.Truncate(d.filePath("h", 16), 600<<10+100); err != nil { // the size entry still says 1 MiB
		t.Fatal(err)
	}
	if n, err := d.ReadAt("h", 16, buf, 600<<10); n != 0 || err != nil {
		t.Fatalf("ReadAt over a shrunk file = (%d, %v), want a miss (0, nil)", n, err)
	}
	// Bytes the file still has, wholly, are served as before.
	if n, err := d.ReadAt("h", 16, buf, 100<<10); n != 4096 || err != nil || buf[0] != 5 {
		t.Fatalf("ReadAt inside the surviving part = (%d, %v)", n, err)
	}
}

// Normal reads at the real end of the head are unchanged: a read that reaches exactly the
// end is whole, and one that asks past it is cut to the recorded size, not a miss.
func TestReadAtAtTheRealHeadEndIsUnchanged(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.WriteChunk("h", 17, bytes.Repeat([]byte{5}, 1<<20), 0)
	waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 17) == 1<<20 })
	buf := make([]byte, 8192)
	if n, err := d.ReadAt("h", 17, buf, 1<<20-8192); n != 8192 || err != nil {
		t.Fatalf("ReadAt ending at the head's end = (%d, %v)", n, err)
	}
	if n, err := d.ReadAt("h", 17, buf, 1<<20-100); n != 100 || err != nil {
		t.Fatalf("ReadAt running past the head's end = (%d, %v), want the 100 bytes that exist", n, err)
	}
}

// ReadAt racing DropRange: whatever the interleaving, a read is whole and verbatim or a miss
// (and under -race, free of data races). Never a short success, an error, or zeros.
func TestReadAtConcurrentWithDropRangeIsWholeOrAMiss(t *testing.T) {
	d := indexCache(t, t.TempDir())
	const fileSize = 10 << 20
	var stop atomic.Bool
	var wg sync.WaitGroup
	bad := make(chan string, 1)
	report := func(msg string) {
		select {
		case bad <- msg:
		default:
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for !stop.Load() {
			n, err := d.ReadAt("h", 18, buf, 600<<10)
			switch {
			case err != nil:
				report("ReadAt returned an error: " + err.Error())
			case n != 0 && n != len(buf):
				report("ReadAt returned a short success")
			case n == len(buf) && buf[0] != 5:
				report("ReadAt returned bytes that were never written")
			}
		}
	}()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		d.WriteChunk("h", 18, bytes.Repeat([]byte{5}, 1<<20), 0)
		waitFor(t, "head write", func() bool { return d.GetAvailableRange("h", 18) == 1<<20 })
		d.DropRange("h", 18, 512<<10, 768<<10, fileSize)
	}
	stop.Store(true)
	wg.Wait()
	select {
	case msg := <-bad:
		t.Fatal(msg)
	default:
	}
}
