package warmup

import (
	"errors"
	"os"
	"slices"
	"testing"
)

func TestChecksSourceMissing(t *testing.T) {
	s := newSwarm(2 * mb).allArrive()
	d := fillEnv(t, s)
	d.verifyBlocks = true
	key := writeChecksKey
	req := FillRequest{Key: key, FileSize: mb, Policy: EvictNone}
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNotWired) {
		t.Fatalf("unsized source accepted by checked fill: %v", err)
	}
	if s.requestCount()+s.fetchCount() != 0 {
		t.Fatal("requested bytes without a size-aware source")
	}
	RangeVerified = func(string, int, int64, int64) bool { return true }
	ReadVerified = func(string, int, int64, []byte) bool {
		t.Error("checked writer used unsized source")
		return false
	}
	d.WriteSizedChunk(key.Hash, key.FileIdx, s.data[:mb], 0, mb)
	d.WriteTail(key.Hash, key.FileIdx, s.data[:mb], 0, mb)
	d.fillIndexTail(tailJob{hash: key.Hash, fileID: key.FileIdx, fileSize: mb, path: d.tailPath(key.Hash, key.FileIdx)})
}

func TestChecksSourceIgnoredWhenDisabled(t *testing.T) {
	s := newSwarm(mb).allArrive()
	d := fillEnv(t, s)
	d.readSizedVerified = func(string, int, int64, int64, []byte) bool {
		t.Fatal("ordinary fill used size-aware source")
		return false
	}
	req := FillRequest{Key: writeChecksKey, FileSize: mb, Policy: EvictNone}
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
}

// Preserve the fixture's verified-piece semantics while requiring an exact
// size match. Remove the global hook so a stray unsized gate fails the test.
func useSizedChecksSource(d *DiskWarmupCache, data []byte) {
	read := ReadVerified
	ReadVerified = nil
	d.verifyBlocks = true
	d.readSizedVerified = func(hash string, id int, size, off int64, dst []byte) bool {
		return size == int64(len(data)) && read(hash, id, off, dst)
	}
}

func TestChecksSourceRejectsShorterFile(t *testing.T) {
	s := newSwarm(3 * mb).allArrive()
	d := fillEnv(t, s)
	useSizedChecksSource(d, s.data)
	key := writeChecksKey
	const claimed = 2 * mb
	attempted := false
	read := d.readSizedVerified
	d.readSizedVerified = func(hash string, id int, size, off int64, dst []byte) bool {
		attempted = true
		if size != claimed {
			t.Fatalf("passed size %d, want %d", size, claimed)
		}
		return read(hash, id, size, off, dst)
	}
	req := FillRequest{Key: key, FileSize: claimed, Policy: EvictNone, Stop: func() bool { return attempted }}
	if _, err := d.FillWindows(req); !errors.Is(err, ErrStopped) || !attempted {
		t.Fatalf("checked fill did not reject shorter size: attempted=%t err=%v", attempted, err)
	}
	if exists(d.filePath(key.Hash, key.FileIdx)) || exists(d.tailPath(key.Hash, key.FileIdx)) {
		t.Fatal("mismatched file persisted")
	}
}

func TestChecksSourceFailedCopyCannotPublish(t *testing.T) {
	dir := t.TempDir()
	// Inspect after all foreground metadata has been drained.
	t.Cleanup(func() {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("failed copy left media or proof: %d files, error %v", len(entries), err)
		}
	})
	d := manualCheckedQueue(indexCache(t, dir).dir, 2)
	key := writeChecksKey
	const claimed = 2 * mb
	const actual = claimed + 1
	RangeVerified = func(string, int, int64, int64) bool { return true }
	ReadVerified = func(string, int, int64, []byte) bool {
		t.Error("unsized fallback after a failed sized copy")
		return true
	}
	var calls []int64
	d.readSizedVerified = func(hash string, id int, size, off int64, dst []byte) bool {
		if hash != key.Hash || id != key.FileIdx || size != claimed || int64(len(dst)) != mb {
			t.Fatal("wrong file identity, length or expected size")
		}
		calls = append(calls, off)
		dst[0] = 1 // A failed resident copy may have modified its destination.
		return size == actual
	}
	buf := make([]byte, mb)
	d.WriteSizedChunk(key.Hash, key.FileIdx, buf, 0, claimed)
	d.WriteTail(key.Hash, key.FileIdx, buf, mb, claimed)
	close(d.writeCh)
	d.writeWorker()
	d.fillIndexTail(tailJob{hash: key.Hash, fileID: key.FileIdx, fileSize: claimed, path: d.tailPath(key.Hash, key.FileIdx)})
	if !slices.Equal(calls, []int64{0, mb, mb}) {
		t.Fatalf("copy offsets %v", calls)
	}
}
