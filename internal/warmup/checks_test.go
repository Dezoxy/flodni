package warmup

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type checkFixture struct {
	d    *DiskWarmupCache
	key  FileKey
	size int64
	tail bool
	f    *os.File
	path string
}

func newCheckFixture(t testing.TB, size int64, tail bool) checkFixture {
	t.Helper()
	headBytes, tailBytes := FileSize, TailWarmupSize
	FileSize, TailWarmupSize = 64<<20, 16<<20
	t.Cleanup(func() { FileSize, TailWarmupSize = headBytes, tailBytes })
	dir := t.TempDir()
	d := &DiskWarmupCache{dir: dir, indexDir: dir, verifyBlocks: true}
	key := FileKey{Hash: strings.Repeat("a", 40), FileIdx: 1}
	path := d.filePath(key.Hash, key.FileIdx)
	if tail {
		path = d.tailPath(key.Hash, key.FileIdx)
	}
	f, err := d.openCacheFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return checkFixture{d, key, size, tail, f, path}
}

func (x checkFixture) write(t testing.TB, off int64, data []byte) {
	t.Helper()
	x.d.tailMu.Lock()
	defer x.d.tailMu.Unlock()
	if _, err := x.f.WriteAt(data, off); err != nil {
		t.Fatal(err)
	}
	if err := x.d.sealWindow(x.key, x.size, x.tail, x.f, off, data); err != nil {
		t.Fatal(err)
	}
}

func (x checkFixture) check(t testing.TB, off int64, want []byte, valid bool) {
	t.Helper()
	dst := make([]byte, len(want))
	err := x.d.readCheckedBlock(x.key, x.size, x.tail, off, dst)
	if (err == nil) != valid || valid && !bytes.Equal(dst, want) {
		t.Fatalf("offset %d: want valid %t, error %v, equal %t", off, valid, err, bytes.Equal(dst, want))
	}
}

func TestChecksIndependentBlocks(t *testing.T) {
	const block = checkBlockSize
	data := bytes.Repeat([]byte{7}, 2*block+19)
	x := newCheckFixture(t, int64(len(data)), false)
	x.write(t, 0, data)
	fi, err := os.Stat(x.path + checksSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 || x.d.ledger[x.path+checksSuffix] != allocatedBytes(fi) {
		t.Fatal("unaccounted or nonprivate proof")
	}
	x.d = &DiskWarmupCache{dir: x.d.dir, indexDir: x.d.dir, verifyBlocks: true}
	x.check(t, 0, data[:block], true)
	x.check(t, block, data[block:2*block], true)
	x.check(t, 2*block, data[2*block:], true)
	if _, err = x.f.WriteAt([]byte{0}, block-1); err != nil {
		t.Fatal(err)
	}
	x.check(t, 0, data[:block], false)
	x.check(t, block, data[block:2*block], true)
	x.write(t, 0, data[:block])
	x.check(t, 0, data[:block], true)
	x.check(t, block, data[block:2*block], true)
	proof, err := os.ReadFile(x.path + checksSuffix)
	if err != nil {
		t.Fatal(err)
	}
	proof[len(proof)-1] ^= 1
	if err = os.WriteFile(x.path+checksSuffix, proof, 0600); err != nil {
		t.Fatal(err)
	}
	x.check(t, 0, data[:block], true)
	x.check(t, 2*block, data[2*block:], false)

	// Identical payload at another offset cannot authorize this block.
	copy(checkSlot(proof, 0), checkSlot(proof, block))
	if err = os.WriteFile(x.path+checksSuffix, proof, 0600); err != nil {
		t.Fatal(err)
	}
	x.check(t, 0, data[:block], false)
	x.check(t, block, data[block:2*block], true)
}

func TestChecksBindWindow(t *testing.T) {
	const size = 256<<20 + 53
	x := newCheckFixture(t, size, true)
	data := bytes.Repeat([]byte{1}, checkBlockSize)
	x.write(t, 0, data)
	x.check(t, 0, data, true)
	x.write(t, TailWarmupSize, data[:53])
	x.check(t, TailWarmupSize, data[:53], true)
	// A legacy window is 53 bytes shorter. Leave its first block intact
	// so only the proof geometry can reject it.
	if err := x.f.Truncate(TailWarmupSize); err != nil {
		t.Fatal(err)
	}
	x.d.tailRangeFor(x.path).setWindow(legacyTailStart(size), TailWarmupSize, size)
	x.check(t, 0, data, false)
	x.write(t, 0, data)
	x.check(t, 0, data, true)
	x.d.tailCoverage.Delete(x.path)
	x.check(t, 0, data, false)
}

func TestChecksMalformedOrMisbound(t *testing.T) {
	data := bytes.Repeat([]byte{1}, 1024)
	x := newCheckFixture(t, int64(len(data)), false)
	x.write(t, 0, data)
	proof, err := os.ReadFile(x.path + checksSuffix)
	if err != nil {
		t.Fatal(err)
	}
	empty := bytes.Clone(proof)
	clear(checkSlot(empty, 0))
	for _, bad := range [][]byte{nil, proof[1:], append(bytes.Clone(proof), 0), append([]byte{0}, proof[1:]...), empty} {
		if err = os.WriteFile(x.path+checksSuffix, bad, 0600); err != nil {
			t.Fatal(err)
		}
		x.check(t, 0, data, false)
	}
	for _, mutate := range []func(*checkFixture){
		func(y *checkFixture) { y.key.FileIdx++ },
		func(y *checkFixture) { y.key.Hash = strings.Repeat("b", 40) },
		func(y *checkFixture) { y.tail = true },
	} {
		y := newCheckFixture(t, x.size, false)
		mutate(&y)
		p := y.d.filePath(y.key.Hash, y.key.FileIdx)
		if y.tail {
			p = y.d.tailPath(y.key.Hash, y.key.FileIdx)
		}
		if err = os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p+checksSuffix, proof, 0600); err != nil {
			t.Fatal(err)
		}
		y.check(t, 0, data, false)
		// Even a correct header must not legitimize another file's slots.
		w, err := y.d.checkWindow(y.key, y.size, y.tail)
		if err != nil {
			t.Fatal(err)
		}
		rebound := bytes.Clone(proof)
		copy(rebound, w.header)
		if err = os.WriteFile(p+checksSuffix, rebound, 0600); err != nil {
			t.Fatal(err)
		}
		y.check(t, 0, data, false)
	}
	if err = os.Remove(x.path + checksSuffix); err != nil {
		t.Fatal(err)
	}
	x.check(t, 0, data, false)
}

func TestChecksVerifiedFragments(t *testing.T) {
	data := bytes.Repeat([]byte{3}, checkBlockSize)
	const part = checkBlockSize / 8
	for _, mode := range []string{"complete", "gap", "overlap", "removal", "replacement", "wrong source"} {
		t.Run(mode, func(t *testing.T) {
			x := newCheckFixture(t, checkBlockSize, false)
			if _, err := x.f.WriteAt(data, 0); err != nil {
				t.Fatal(err)
			}
			x.write(t, 0, data[:part])
			x.check(t, 0, data, false)
			switch mode {
			case "overlap":
				x.write(t, 1, data[1:part])
			case "removal":
				x.d.removals.Add(1)
			case "replacement":
				if err := os.Remove(x.path); err != nil {
					t.Fatal(err)
				}
				next, err := os.OpenFile(x.path, os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = next.Close() }()
				x.f = next
				if _, err = x.f.WriteAt(data, 0); err != nil {
					t.Fatal(err)
				}
			case "wrong source":
				if _, err := x.f.WriteAt([]byte{9}, 0); err != nil {
					t.Fatal(err)
				}
			}
			for i := 1; i < 8; i++ {
				if mode == "gap" && i == 1 {
					continue
				}
				x.write(t, int64(i*part), data[i*part:(i+1)*part])
			}
			x.check(t, 0, data, mode == "complete")
		})
	}
}

func TestChecksQuotaAndConfinement(t *testing.T) {
	x := newCheckFixture(t, 8, false)
	data := []byte("abcdefgh")
	x.write(t, 0, data)
	original := x.d.TrackedBytes()
	x.d.sharedQuota.Store(original)
	seal := func() error {
		x.d.tailMu.Lock()
		defer x.d.tailMu.Unlock()
		return x.d.sealWindow(x.key, x.size, false, x.f, 0, data)
	}
	if !errors.Is(seal(), ErrNoRoom) {
		t.Fatal("no room for atomic replacement")
	}
	x.d.sharedQuota.Store(0)
	x.d.allocation = testAllocationGuard(t, x.d.dir, 0)
	if !errors.Is(seal(), ErrNoRoom) {
		t.Fatal("physical refusal ignored")
	}
	x.d.allocation = nil
	x.check(t, 0, data, true)
	if x.d.TrackedBytes() != original {
		t.Fatal("lost prior charge")
	}
	for _, path := range []string{x.path + checksSuffix, x.path} {
		dst := filepath.Join(t.TempDir(), "copy")
		if err := os.Link(path, dst); err != nil {
			t.Fatal(err)
		}
		x.check(t, 0, data, false)
		if seal() == nil {
			t.Fatal("accepted multiple hard links")
		}
		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path, dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dst, path); err != nil {
			t.Fatal(err)
		}
		x.check(t, 0, data, false)
		if seal() == nil {
			t.Fatal("accepted link")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dst, path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChecksLimits(t *testing.T) {
	x := newCheckFixture(t, 123, false)
	data := make([]byte, 123)
	x.write(t, 0, data)
	x.check(t, 0, data[:122], false)
	x.check(t, 1, data, false)
	x.check(t, -1, data, false)
	x.check(t, math.MaxInt64, data, false)
	for _, off := range []int64{-1, 1, math.MaxInt64} {
		if x.d.sealWindow(x.key, x.size, false, x.f, off, data) == nil {
			t.Fatal("accepted out-of-window write")
		}
	}
	x.d.verifyBlocks = false
	x.check(t, 0, data, false)
	x.d.verifyBlocks = true
	x.size = 0
	x.check(t, 0, data, false)
	x.size = 123
	for _, key := range []FileKey{{x.key.Hash, 0}, {"../bad", 1}, {strings.Repeat("A", 40), 1}, {strings.Repeat("z", 40), 1}} {
		if x.d.sealWindow(key, 123, false, x.f, 0, data) == nil {
			t.Fatal("accepted invalid identity")
		}
	}
	if checksFootprint(1) != 4096 || checksFootprint(128<<20) != 8192 || checksFootprint(0) != 0 || checksFootprint(math.MaxInt64) != 0 {
		t.Fatal("unexpected checks footprint")
	}
	if checksSize(MaxCheckWindowBytes+tailPage-1) != 96+4097*32 || checksSize(MaxCheckWindowBytes+tailPage) != 0 {
		t.Fatal("incorrect bound for an aligned tail")
	}
}

func TestChecksFileSizeAndTruncation(t *testing.T) {
	x := newCheckFixture(t, math.MaxInt64, false)
	data := make([]byte, checkBlockSize)
	x.write(t, 0, data)
	x.check(t, 0, data, true)
	x.size-- // same head geometry
	x.check(t, 0, data, false)
	x.size++
	if err := x.f.Truncate(checkBlockSize - 1); err != nil {
		t.Fatal(err)
	}
	x.check(t, 0, data, false)
}

func TestChecksStageFailure(t *testing.T) {
	x := newCheckFixture(t, 4, false)
	data := []byte("test")
	x.write(t, 0, data)
	original := x.d.TrackedBytes()
	space := checksFootprint(x.size)
	x.d.sharedQuota.Store(original + space)
	// Simulate unexpectedly expensive storage at the stage's post-sync stat.
	prev := allocatedBytes
	defer func() { allocatedBytes = prev }()
	allocatedBytes = func(fi os.FileInfo) int64 {
		if strings.HasPrefix(fi.Name(), fillStagePrefix) {
			return space + 1
		}
		return prev(fi)
	}
	if err := x.d.sealWindow(x.key, x.size, false, x.f, 0, data); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("expected refusal after staging, got %v", err)
	}
	entries, err := os.ReadDir(x.d.dir)
	if err != nil || len(entries) != 2 || x.d.TrackedBytes() != original {
		t.Fatal("failed replacement left stage or lost prior charge")
	}
	x.check(t, 0, data, true)
}

// Compare a hot cached-descriptor read with one fresh checked block.
// Both loops report the 128 KiB delivered to the caller, on the host FS.
func BenchmarkCheckedRead128KiB(b *testing.B) {
	x := newCheckFixture(b, checkBlockSize, false)
	data := bytes.Repeat([]byte{5}, checkBlockSize)
	x.write(b, 0, data)
	b.Run("ordinary", func(b *testing.B) {
		d := &DiskWarmupCache{dir: x.d.dir, indexDir: x.d.dir}
		defer d.closeHandle(x.path)
		dst := make([]byte, 128<<10)
		b.ReportAllocs()
		b.SetBytes(int64(len(dst)))
		for b.Loop() {
			if n, err := d.ReadAt(x.key.Hash, x.key.FileIdx, dst, 0); err != nil || n != len(dst) {
				b.Fatalf("ordinary read: n=%d err=%v", n, err)
			}
		}
		if !bytes.Equal(dst, data[:len(dst)]) {
			b.Fatal("bad ordinary bytes")
		}
	})
	b.Run("checked", func(b *testing.B) {
		scratch := make([]byte, checkBlockSize)
		dst := make([]byte, 128<<10)
		b.ReportAllocs()
		b.SetBytes(int64(len(dst)))
		for b.Loop() {
			if err := x.d.readCheckedBlock(x.key, x.size, false, 0, scratch); err != nil {
				b.Fatal(err)
			}
			copy(dst, scratch)
		}
		if !bytes.Equal(dst, data[:len(dst)]) {
			b.Fatal("bad checked bytes")
		}
	})
}
