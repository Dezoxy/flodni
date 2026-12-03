package warmup

import (
	"bytes"
	"os"
	"sync/atomic"
	"testing"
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
	before := totalSize(d)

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
