package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"flodni/internal/gostorm/torr"
	"flodni/internal/warmup"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// Keep the production FUSE read handler, with a synthetic open and engine.
// Direct I/O forces the second read back through the handler.
type repairFile struct {
	fs.Inode
	h *MkvHandle
}

func (f *repairFile) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Size, out.Mode = uint64(f.h.size), 0444
	return 0
}

func (f *repairFile) Open(context.Context, uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return struct{ fs.FileReader }{f.h}, fuse.FOPEN_DIRECT_IO, 0
}

func mountedRepairRead(t *testing.T, h *MkvHandle) func(int, int64) []byte {
	t.Helper()
	root := &fs.Inode{}
	opts := fuseOptions(gc())
	opts.AllowOther, opts.DirectMount = false, true
	opts.OnAdd = func(ctx context.Context) {
		node := root.NewPersistentInode(ctx, &repairFile{h: h}, fs.StableAttr{Mode: syscall.S_IFREG})
		root.AddChild("test.mkv", node, false)
	}
	dir := t.TempDir()
	server, err := fs.Mount(dir, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Error(err)
		}
	})
	f, err := os.Open(filepath.Join(dir, "test.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return func(n int, off int64) []byte {
		buf := make([]byte, n)
		if got, err := f.ReadAt(buf, off); err != nil || got != n {
			t.Fatalf("mounted read at %d: %d bytes, %v", off, got, err)
		}
		return buf
	}
}

func useRepairedBytes(t *testing.T) {
	t.Helper()
	old := warmup.ReadVerified
	warmup.ReadVerified = func(_ string, _ int, off int64, dst []byte) bool {
		fillPattern(dst, off)
		return true
	}
	t.Cleanup(func() { warmup.ReadVerified = old })
}

func TestWarmupReadAcrossPieceRepair(t *testing.T) {
	fe := useEngineReadPath(t)
	hash := useDiskWarmup(t)
	h := engineHandle("/test/repair.mkv", 100*mb)
	h.hash, h.usesWarmup = hash, true
	watchPath(t, h.path, hash, 3, h.size)
	cfg := *gc()
	cfg.StreamingThreshold = 1
	globalConfig.Store(&cfg)
	const lo, hi = 1<<20 - 31, 1<<20 + 65537
	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 3, Lo: lo, Hi: hi, Size: h.size}}
	})
	timers := stubDropTimer(t)
	useRepairedBytes(t)
	old := warmup.RangeVerified
	warmup.RangeVerified = func(string, int, int64, int64) bool { return true }
	t.Cleanup(func() { warmup.RangeVerified = old })
	fe.aheadFn = func(i int, off int64, buf, dest []byte, onFill func(int, bool, error)) (int, error) {
		if i != 0 || off != 0 || len(buf) < hi || len(dest) > lo {
			t.Errorf("unexpected fetch %d at %d: window=%d request=%d", i, off, len(buf), len(dest))
			return fillAhead(off, buf, dest, onFill)
		}
		fillPattern(buf, off)
		clear(buf[lo:hi]) // read-ahead copied these bytes before verification
		copy(dest, buf)
		onFill(hi, false, nil)
		onPieceHashFailed(metainfo.NewHashFromHex(hash), lo, hi-lo)
		// The engine has repaired the piece by the time the same fill ends.
		onFill(len(buf), true, nil)
		return len(dest), nil
	}

	read := func(n int, off int64) []byte { return readBytes(t, h, n, off) }
	if os.Getenv("FLODNI_TEST_REPAIR_FUSE") == "1" {
		read = mountedRepairRead(t, h)
	}
	if !bytes.Equal(read(65536, 0), wantPattern(65536, 0)) {
		t.Fatal("opening read differs")
	}
	waitUntil(t, "head write", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) >= hi })
	timers.fire() // discard any late RAM copy so only the disk window can satisfy this read
	const start, n = lo - 4096, hi - lo + 8192
	if !bytes.Equal(read(n, start), wantPattern(n, start)) {
		t.Fatal("warmup served pre-repair bytes from the late fill")
	}
	if len(fe.aheadCalls()) != 1 || len(fe.blockCalls()) != 0 {
		t.Fatal("warmup needed another engine fetch")
	}
}
