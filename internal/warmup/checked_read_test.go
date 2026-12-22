package warmup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadCheckedNoBypass(t *testing.T) {
	for _, tail := range []bool{false, true} {
		x := newCheckFixture(t, 128, tail)
		src := make([]byte, 128)
		src[0] = 1
		x.write(t, 0, src)
		tr := x.d.tailRangeFor(x.path)
		tr.setWindow(0, x.size, x.size)
		tr.add(0, x.size)
		dst := make([]byte, 1)
		var n int
		if tail {
			n, _ = x.d.ReadTail(x.key.Hash, 1, dst, 0, x.size)
		} else {
			n, _ = x.d.ReadAt(x.key.Hash, 1, dst, 0)
		}
		if n != 0 || dst[0] != 0 {
			t.Errorf("tail=%t: unchecked method returned bytes", tail)
		}
		x.d.closeHandle(x.path)
	}
}

func TestReadCheckedRepairAndRestart(t *testing.T) {
	const block = checkBlockSize
	data := newSwarm(2*block + 15).data
	x := newCheckFixture(t, int64(len(data)), false)
	x.write(t, 0, data)
	dst := make([]byte, 32)
	off := int64(block - 16)
	read := func(repair func(context.Context, int64, []byte) error) error {
		n, disk, err := x.d.ReadChecked(t.Context(), x.key, x.size, off, dst, repair)
		if err == nil && (disk.Tail != 0 || n != len(dst) || !bytes.Equal(dst, data[off:off+32])) {
			t.Fatal("wrong successful cross-block read")
		}
		if err != nil && (n != 0 || disk != (CheckedOrigins{}) || !bytes.Equal(dst, make([]byte, len(dst)))) {
			t.Fatal("failed read exposed prefix")
		}
		return err
	}
	if err := read(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := x.f.WriteAt([]byte{data[block+500] ^ 1}, block+500); err != nil {
		t.Fatal(err)
	}
	if err := read(nil); err == nil {
		t.Fatal("accepted changed block outside requested slice")
	}
	rejected := errors.New("source unavailable")
	if err := read(func(context.Context, int64, []byte) error { return rejected }); !errors.Is(err, rejected) {
		t.Fatal("lost source error")
	}
	calls := 0
	if err := read(func(ctx context.Context, start int64, b []byte) error {
		calls++
		if !x.d.tailMu.TryLock() {
			t.Fatal("repair under write lock")
		}
		x.d.tailMu.Unlock()
		if start != block || len(b) != block {
			t.Fatalf("repair %d+%d", start, len(b))
		}
		copy(b, data[start:])
		return nil
	}); err != nil || calls != 1 {
		t.Fatalf("repair calls=%d, err=%v", calls, err)
	}
	x.d = &DiskWarmupCache{dir: x.d.dir, indexDir: x.d.indexDir, verifyBlocks: true}
	if err := read(nil); err != nil {
		t.Fatalf("offline restart: %v", err)
	}
	x.check(t, 2*block, data[2*block:], true)
}

func TestReadCheckedProofRequired(t *testing.T) {
	data := newSwarm(2 * checkBlockSize).data
	x := newCheckFixture(t, int64(len(data)), false)
	x.write(t, 0, data)
	dst := make([]byte, 1)
	read := func() error { _, _, err := x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, nil); return err }
	if err := read(); err != nil {
		t.Fatal(err)
	}
	p := x.path + checksSuffix
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	checkSlot(raw, 0)[0] ^= 1
	if err = os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if read() == nil {
		t.Fatal("memo survived changed proof")
	}
	if err = os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if read() == nil {
		t.Fatal("memo survived missing proof")
	}
	n, _, err := x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, func(_ context.Context, off int64, b []byte) error { copy(b, data[off:]); return nil })
	if err != nil || n != 1 || dst[0] != data[0] {
		t.Fatal("fresh source failed")
	}
	x.check(t, 0, data[:checkBlockSize], true)
	x.check(t, checkBlockSize, data[checkBlockSize:], false)
}

func TestReadCheckedTailAndOverlap(t *testing.T) {
	const size = 3*checkBlockSize + 47
	x := newCheckFixture(t, size, true)
	data := newSwarm(size).data
	TailWarmupSize = 2 * checkBlockSize
	start := TailStart(size)
	tr := x.d.tailRangeFor(x.path)
	tr.setWindow(start, size-start, size)
	tr.add(0, size-start)
	x.write(t, 0, data[start:])
	head := x.d.filePath(x.key.Hash, 1)
	if err := os.WriteFile(head, data, 0600); err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, 66)
	off := int64(size - len(dst))
	n, disk, err := x.d.ReadChecked(t.Context(), x.key, size, off, dst, nil)
	if err != nil || disk.Tail != len(dst) || n != len(dst) || !bytes.Equal(dst, data[off:]) {
		t.Fatal("missed overlapping verified tail")
	}
	if err := os.Remove(head); err != nil {
		t.Fatal(err)
	}
	if _, err := x.f.WriteAt([]byte{data[size-1] ^ 1}, size-start-1); err != nil {
		t.Fatal(err)
	}
	n, disk, err = x.d.ReadChecked(t.Context(), x.key, size, size-5, dst[:5], func(_ context.Context, off int64, b []byte) error {
		if off != size-47 || len(b) != 47 {
			t.Fatalf("wrong tail repair %d+%d", off, len(b))
		}
		copy(b, data[off:])
		return nil
	})
	if err != nil || disk != (CheckedOrigins{}) || n != 5 || !bytes.Equal(dst[:5], data[size-5:]) {
		t.Fatal("tail repair failed")
	}
	x.check(t, 2*checkBlockSize, data[size-47:], true)
}

func TestReadCheckedMissAndPartialClaim(t *testing.T) {
	const size = 5 * checkBlockSize
	x := newCheckFixture(t, size, false)
	FileSize, TailWarmupSize = checkBlockSize, checkBlockSize
	data := newSwarm(size).data
	x.write(t, 0, data[:checkBlockSize])
	dst := make([]byte, 32)
	if n, _, err := x.d.ReadChecked(t.Context(), x.key, size, 2*checkBlockSize, dst, nil); n != 0 || err != nil {
		t.Fatal("ordinary miss changed")
	}
	off := int64(checkBlockSize - 8)
	if n, _, err := x.d.ReadChecked(t.Context(), x.key, size, off, dst, nil); n != 0 || err == nil {
		t.Fatal("partial success")
	}
	n, disk, err := x.d.ReadChecked(t.Context(), x.key, size, off, dst, func(_ context.Context, start int64, b []byte) error {
		copy(b, data[start:])
		return nil
	})
	if err != nil || disk != (CheckedOrigins{Head: 8}) || n != len(dst) || !bytes.Equal(dst, data[off:off+32]) {
		t.Fatal("remaining range not verified")
	}
}

func TestReadCheckedStaleRepair(t *testing.T) {
	for _, mode := range []string{"remove", "swap", "cancel", "quota", "unrelated", "readonly", "unavailable", "hole"} {
		t.Run(mode, func(t *testing.T) {
			x := newCheckFixture(t, 512, false)
			raw := make([]byte, 512)
			if _, err := x.f.Write(raw); err != nil {
				t.Fatal(err)
			}
			if mode == "readonly" {
				if err := x.f.Chmod(0400); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "unavailable" {
				x.d.allocation = testAllocationGuard(t, x.d.dir, 0)
				x.d.allocation.sample = nil
			}
			if mode == "hole" {
				if err := x.f.Truncate(0); err != nil {
					t.Fatal(err)
				}
				if err := x.f.Truncate(x.size); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dst := []byte{123}
			n, _, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error {
				b[0] = 42
				switch mode {
				case "unrelated":
					x.d.RemoveHash(strings.Repeat("b", 40))
				case "remove":
					x.d.RemoveHash(x.key.Hash)
				case "swap":
					if err := os.Remove(x.path); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(x.path, raw, 0600); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					cancel()
				case "quota":
					x.d.sharedQuota.Store(1)
				}
				return nil
			})
			if mode != "remove" && mode != "swap" && mode != "cancel" {
				if err != nil || n != 1 || dst[0] != 42 || x.d.checked.unpersisted.Load() != 1 {
					t.Fatal("cache refusal prevented verified response")
				}
			} else if err == nil || n != 0 || dst[0] != 0 {
				t.Fatal("obsolete response")
			}
			if exists(x.path + checksSuffix) {
				t.Fatal("published stale proof")
			}
			if mode == "remove" {
				if exists(x.path) {
					t.Fatal("recreated removed cache")
				}
			} else if got, e := os.ReadFile(x.path); e != nil || !bytes.Equal(got, raw) {
				t.Fatal("modified wrong window")
			}
		})
	}
}

func TestReadCheckedConcurrentReaders(t *testing.T) {
	x := newCheckFixture(t, checkBlockSize, false)
	data := newSwarm(x.size).data
	x.write(t, 0, data)
	var group sync.WaitGroup
	for i := range 8 {
		group.Go(func() {
			dst := make([]byte, 128)
			for range 4 {
				n, _, err := x.d.ReadChecked(t.Context(), x.key, x.size, int64(i), dst, nil)
				if err != nil || n != len(dst) || !bytes.Equal(dst, data[i:i+128]) {
					t.Error("wrong concurrent read")
					return
				}
				clear(dst)
			}
		})
	}
	group.Wait()
}

func TestReadCheckedUnrelatedRemovalDuringDiskRead(t *testing.T) {
	x := newCheckFixture(t, 512, false)
	data := newSwarm(x.size).data
	x.write(t, 0, data)
	r := checkedRequest{d: x.d, key: x.key, size: x.size, end: 16, gen: x.d.writeGeneration()}
	if err := r.claims(0); err != nil {
		t.Fatal(err)
	}
	x.d.RemoveHash(strings.Repeat("b", 40))
	if part := r.next(0); !bytes.Equal(part.data, data) || r.current() != nil {
		t.Fatal("unrelated eviction forced a source request")
	}
}

func TestReadCheckedCancelledDisk(t *testing.T) {
	x := newCheckFixture(t, 512, false)
	raw := make([]byte, x.size)
	if _, err := x.f.Write(raw); err != nil {
		t.Fatal(err)
	}
	guard := testAllocationGuard(t, x.d.dir, 2<<20)
	entered, release := make(chan struct{}), make(chan struct{})
	sample := guard.sample
	guard.sample = func() (allocationStats, error) {
		close(entered)
		<-release
		return sample()
	}
	x.d.allocation = guard
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst := []byte{123}
	done := make(chan error, 1)
	go func() {
		_, _, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error { b[0] = 42; return nil })
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("did not reach disk guard: %v", err)
	}
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || dst[0] != 0 {
		t.Error("cancellation lost")
	}
	dst[0] = 7 // reusable as soon as the caller gets cancellation
	close(release)
	x.d.tailMu.Lock()
	x.d.tailMu.Unlock()
	if dst[0] != 7 || exists(x.path+checksSuffix) {
		t.Fatal("late write after cancellation")
	}
}

func BenchmarkReadChecked(b *testing.B) {
	x := newCheckFixture(b, 2*checkBlockSize, false)
	data := newSwarm(x.size).data
	x.write(b, 0, data)
	for name, off := range map[string]int64{"one": 0, "crossing": checkBlockSize - 64*1024} {
		b.Run(name, func(b *testing.B) {
			dst := make([]byte, 128<<10)
			read := func() {
				n, origins, err := x.d.ReadChecked(b.Context(), x.key, x.size, off, dst, nil)
				if err != nil || n != len(dst) || origins.Head != n {
					b.Fatal("checked read failed")
				}
			}
			read()
			b.ReportAllocs()
			b.SetBytes(int64(len(dst)))
			for b.Loop() {
				read()
			}
			if !bytes.Equal(dst, data[off:off+int64(len(dst))]) {
				b.Fatal("wrong bytes")
			}
		})
	}
}

func TestReadCheckedMixedOrigins(t *testing.T) {
	const size = 2*checkBlockSize + tailPage
	x := newCheckFixture(t, size, true)
	FileSize, TailWarmupSize = checkBlockSize, 2*checkBlockSize
	data := newSwarm(size).data
	start := TailStart(size)
	tr := x.d.tailRangeFor(x.path)
	tr.setWindow(start, size-start, size)
	tr.add(0, size-start)
	if _, err := x.f.Write(data[start:]); err != nil {
		t.Fatal(err)
	}
	head := x.d.filePath(x.key.Hash, 1)
	f, err := os.OpenFile(head, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	checkFixture{x.d, x.key, size, false, f, head}.write(t, 0, data[:FileSize])
	dst := make([]byte, 32)
	off := FileSize - 15
	n, origins, err := x.d.ReadChecked(t.Context(), x.key, size, off, dst, func(_ context.Context, base int64, b []byte) error {
		if base != start || len(b) != checkBlockSize {
			t.Fatal("wrong overlapping block")
		}
		copy(b, data[base:])
		return nil
	})
	if err != nil || n != 32 || origins != (CheckedOrigins{Head: 15}) || !bytes.Equal(dst, data[off:off+32]) {
		t.Fatalf("mixed repair: n=%d origins=%v err=%v", n, origins, err)
	}
	n, origins, err = x.d.ReadChecked(t.Context(), x.key, size, off, dst, nil)
	if err != nil || n != 32 || origins != (CheckedOrigins{Head: 15, Tail: 17}) || !bytes.Equal(dst, data[off:off+32]) {
		t.Fatalf("mixed disk: n=%d origins=%v err=%v", n, origins, err)
	}
}

func TestReadCheckedLegacyTail(t *testing.T) {
	const size = 4*checkBlockSize + 93
	x := newCheckFixture(t, size, true)
	FileSize, TailWarmupSize = checkBlockSize, checkBlockSize
	start := legacyTailStart(size)
	tr := x.d.tailRangeFor(x.path)
	tr.setWindow(start, size-start, size)
	tr.add(0, size-start)
	data := newSwarm(size).data
	x.write(t, 0, data[start:])
	dst := make([]byte, 16)
	if n, _, err := x.d.ReadChecked(t.Context(), x.key, size, start-16, dst, nil); err != nil || n != 0 {
		t.Fatal("legacy leading gap claimed")
	}
	if n, _, err := x.d.ReadChecked(t.Context(), x.key, size, start, dst, nil); err != nil || n != len(dst) || !bytes.Equal(dst, data[start:start+16]) {
		t.Fatal("legacy payload unavailable")
	}
	if err := os.Remove(x.path + checksSuffix); err != nil {
		t.Fatal(err)
	}
	n, _, err := x.d.ReadChecked(t.Context(), x.key, size, start, dst, func(_ context.Context, off int64, b []byte) error {
		if off != start {
			t.Fatal("shifted legacy window")
		}
		tr.setWindow(TailStart(size), size-TailStart(size), size)
		copy(b, data[off:])
		return nil
	})
	if err == nil || n != 0 || exists(x.path+checksSuffix) {
		t.Fatal("stale tail published or served")
	}
}

func TestReadCheckedSlotBound(t *testing.T) {
	release := make(chan struct{})
	defer func() {
		close(release)
		// Exhaust then return every permit to join the blocked operations.
		for range cap(checkedSlots) {
			checkedSlots <- struct{}{}
		}
		for range cap(checkedSlots) {
			<-checkedSlots
		}
	}()
	for range cap(checkedSlots) {
		ctx, cancel := context.WithCancel(t.Context())
		err := checkedIO(ctx, func() error {
			cancel()
			<-release
			return nil
		})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatal("cancelled caller held by disk operation")
		}
	}
	if len(checkedSlots) != cap(checkedSlots) {
		t.Fatal("cancelled I/O released a slot before returning")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(checkedIO(ctx, func() error { t.Error("unexpected work"); return nil }), context.Canceled) {
		t.Fatal("admission ignored cancellation")
	}
}

func TestReadCheckedCancelBeforePublication(t *testing.T) {
	x := newCheckFixture(t, 512, false)
	if _, err := x.f.Write(make([]byte, x.size)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := allocatedBytes
	defer func() { allocatedBytes = previous }()
	allocatedBytes = func(fi os.FileInfo) int64 {
		if strings.HasPrefix(fi.Name(), fillStagePrefix) {
			cancel()
		}
		return previous(fi)
	}
	dst := []byte{123}
	n, _, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error { b[0] = 42; return nil })
	x.d.tailMu.Lock()
	defer x.d.tailMu.Unlock()
	entries, e := os.ReadDir(x.d.dir)
	if !errors.Is(err, context.Canceled) || n != 0 || dst[0] != 0 || e != nil || len(entries) != 1 {
		t.Fatal("cancellation published a proof or left a staged file")
	}
}

func TestReadCheckedRepairBound(t *testing.T) {
	x := newCheckFixture(t, 512, false)
	data := newSwarm(x.size).data
	x.write(t, 0, data)
	for range cap(checkedRepairs) {
		checkedRepairs <- struct{}{}
	}
	defer func() {
		for range cap(checkedRepairs) {
			<-checkedRepairs
		}
	}()
	dst := make([]byte, 16)
	if n, _, err := x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, nil); err != nil || n != len(dst) {
		t.Fatal("blocked a healthy hit behind source repairs")
	}
	if err := os.Remove(x.path + checksSuffix); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	n, _, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(context.Context, int64, []byte) error {
		t.Fatal("repair started without admission")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || n != 0 || !bytes.Equal(dst, make([]byte, len(dst))) {
		t.Fatal("failed to cancel a waiting repair")
	}
}

func TestReadCheckedRepairCoveredOverlap(t *testing.T) {
	x := newCheckFixture(t, checkBlockSize, true)
	data := newSwarm(x.size).data
	tr := x.d.tailRangeFor(x.path)
	tr.setWindow(0, x.size, x.size)
	tr.add(0, x.size)
	x.write(t, 0, data)
	if _, err := x.f.WriteAt([]byte{data[0] ^ 1}, 0); err != nil {
		t.Fatal(err)
	}
	head := x.d.filePath(x.key.Hash, x.key.FileIdx)
	if err := os.WriteFile(head, data[:128<<10], 0600); err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, 128<<10)
	n, origins, err := x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, func(_ context.Context, off int64, b []byte) error {
		if off != 0 || len(b) != len(data) {
			t.Fatal("repair did not request the complete block")
		}
		copy(b, data)
		return nil
	})
	if err != nil || n != len(dst) || origins != (CheckedOrigins{}) || !bytes.Equal(dst, data[:n]) {
		t.Fatal("verified source failed")
	}
	clear(dst)
	n, origins, err = x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, nil)
	if err != nil || n != len(dst) || origins.Tail != n || !bytes.Equal(dst, data[:n]) {
		t.Fatal("partial head prevented durable repair of covered tail")
	}
	if fi, err := os.Stat(head); err != nil || fi.Size() != 128<<10 || exists(head+checksSuffix) {
		t.Fatal("changed the partial head")
	}
}

func TestReadCheckedShrunkenHead(t *testing.T) {
	x := newCheckFixture(t, 2*checkBlockSize, false)
	data := newSwarm(x.size).data
	x.write(t, 0, data)
	proof, err := os.ReadFile(x.path + checksSuffix)
	if err != nil {
		t.Fatal(err)
	}
	// Model a new process with a smaller configured head.
	FileSize = checkBlockSize
	d := &DiskWarmupCache{dir: x.d.dir, indexDir: x.d.indexDir, verifyBlocks: true}
	dst := make([]byte, 128<<10)
	offline := func() {
		n, _, err := d.ReadChecked(t.Context(), x.key, x.size, 0, dst, nil)
		if err == nil || n != 0 {
			t.Fatal("oversized head trusted offline")
		}
	}
	offline()
	n, disk, err := d.ReadChecked(t.Context(), x.key, x.size, 0, dst, func(_ context.Context, off int64, b []byte) error {
		if off != 0 || len(b) != checkBlockSize {
			t.Fatal("unexpected repair extent")
		}
		copy(b, data)
		b[0] ^= 1 // distinguish the fresh source from the original media
		return nil
	})
	if err != nil || n != len(dst) || disk != (CheckedOrigins{}) || dst[0] != data[0]^1 || !bytes.Equal(dst[1:], data[1:n]) {
		t.Fatal("fresh source did not recover the read")
	}
	offline()
	for path, want := range map[string][]byte{x.path: data, x.path + checksSuffix: proof} {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Fatal("changed oversized cache window or its proof")
		}
	}
}

func TestReadCheckedShrunkenHeadCleanup(t *testing.T) {
	x := newCheckFixture(t, (17<<20)+1, false)
	x.write(t, 0, make([]byte, x.size))
	if !exists(x.path + checksSuffix) {
		t.Fatal("missing initial proof")
	}
	x.d.sizeCache.Store(x.path, sizeEntry{size: x.size, updatedAt: time.Now().Add(-time.Minute)})
	FileSize = 1 << 20
	if x.d.HeadReady(x.key.Hash, x.key.FileIdx) || exists(x.path) || exists(x.path+checksSuffix) {
		t.Fatal("ordinary oversized cleanup left head or proof")
	}
}

func TestReadCheckedConcurrentRepairKeepsNextHit(t *testing.T) {
	const block = checkBlockSize
	x := newCheckFixture(t, 2*block, false)
	data := newSwarm(x.size).data
	x.write(t, 0, data)
	if _, err := x.f.WriteAt([]byte{data[0] ^ 1}, 0); err != nil {
		t.Fatal(err)
	}
	// The winning repair must change the media version even on coarse clocks.
	old := time.Unix(1, 0)
	if err := os.Chtimes(x.path, old, old); err != nil {
		t.Fatal(err)
	}
	const off = block - 16
	calls := 0
	source := func(_ context.Context, at int64, b []byte) error {
		calls++
		if at != 0 || len(b) != block {
			return errors.New("healthy block requested from source")
		}
		copy(b, data)
		return nil
	}
	read := func(repair func(context.Context, int64, []byte) error) {
		dst := make([]byte, 32)
		n, disk, err := x.d.ReadChecked(t.Context(), x.key, x.size, off, dst, repair)
		if err != nil || n != len(dst) || disk != (CheckedOrigins{Head: 16}) || !bytes.Equal(dst, data[off:off+32]) {
			t.Fatalf("cross-block read: n=%d origins=%v err=%v", n, disk, err)
		}
	}
	read(func(ctx context.Context, at int64, b []byte) error {
		// Interleave an identical request after the first has claimed the
		// damaged window but before it can attempt its own writeback.
		if at == 0 {
			read(source)
		}
		return source(ctx, at, b)
	})
	if calls != 2 || x.d.checked.unpersisted.Load() != 1 {
		t.Fatalf("calls=%d declined writes=%d", calls, x.d.checked.unpersisted.Load())
	}
}
