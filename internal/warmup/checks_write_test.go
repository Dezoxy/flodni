package warmup

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

var writeChecksKey = FileKey{strings.Repeat("a", 40), 1}

func assertWindowChecks(t *testing.T, d *DiskWarmupCache, data []byte, tail bool) {
	t.Helper()
	size := int64(len(data))
	start, length := int64(0), min(size, FileSize)
	if tail {
		start, length = d.tailWindow(d.tailPath(writeChecksKey.Hash, writeChecksKey.FileIdx), size)
	}
	for off := int64(0); off < length; off += checkBlockSize {
		n := min(checkBlockSize, length-off)
		dst := make([]byte, n)
		err := d.readCheckedBlock(writeChecksKey, size, tail, off, dst)
		if err != nil || !bytes.Equal(dst, data[start+off:start+off+n]) {
			t.Fatalf("tail=%t offset=%d: missing or incorrect proof: %v", tail, off, err)
		}
	}
}

func TestChecksWriteFillWindows(t *testing.T) {
	for _, trigger := range []string{TriggerWarmAdd, TriggerCatchup} {
		t.Run(trigger, func(t *testing.T) {
			const size = 8*mb + 31 // overlapping windows, short final block
			s := newSwarm(size).allArrive()
			d := fillEnv(t, s)
			useSizedChecksSource(d, s.data)
			req := FillRequest{Key: writeChecksKey, FileSize: size, Policy: EvictNeverPlayed, Trigger: trigger}
			if _, err := d.FillWindows(req); err != nil {
				t.Fatal(err)
			}
			assertWindowChecks(t, d, s.data, false)
			assertWindowChecks(t, d, s.data, true)
		})
	}
}

func TestChecksWriteAdmission(t *testing.T) {
	s := newSwarm(mb)
	d := fillEnv(t, s)
	req := FillRequest{Key: writeChecksKey, FileSize: mb, RoomOnly: true, Policy: EvictNone}
	d.sharedQuota.Store(2 * mb)
	if _, err := d.FillWindows(req); err != nil {
		t.Fatalf("disabled writer charged checks: %v", err)
	}
	useSizedChecksSource(d, s.data)
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing companions were not charged: %v", err)
	}
	d.sharedQuota.Store(2*mb + 2*checksFootprint(mb))
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
}

func TestChecksWriteRollingReplayRejectsDamage(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "rolling")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, fillChunk)
	data := newSwarm(2 * fillChunk).data
	get := func(off, n int64) error {
		copy(buf, data[off:off+n])
		return nil
	}
	replay, err := stageRollingWindows(f, buf, get, 0, 2*fillChunk, 2*fillChunk, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	const shift = fillChunk / 2
	if err := replay(shift, fillChunk); err != nil || !bytes.Equal(buf, data[shift:shift+fillChunk]) {
		t.Fatalf("shifted replay: %v", err)
	}
	// The altered byte is outside the requested slice but inside its second
	// original verified interval. Never trust a subset without its proof.
	at := int64(len(data) - 1)
	if _, err := f.WriteAt([]byte{data[at] ^ 1}, at); err != nil {
		t.Fatal(err)
	}
	if replay(shift, fillChunk) == nil {
		t.Fatal("damaged rolling scratch became a verified source")
	}
}

func TestChecksWriteOldBytesStayUntrusted(t *testing.T) {
	const size = 10 * mb
	s := newSwarm(size).allArrive()
	d := fillEnv(t, s)
	key := writeChecksKey
	path := d.filePath(key.Hash, key.FileIdx)
	d.writeHeadLocked(path, 0, bytes.Repeat([]byte{9}, int(mb+17)))
	useSizedChecksSource(d, s.data)
	req := FillRequest{Key: key, FileSize: size, Policy: EvictNeverPlayed, Trigger: TriggerCatchup}
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, mb)
	for _, off := range []int64{0, mb} {
		if d.readCheckedBlock(key, size, false, off, dst) == nil {
			t.Fatalf("trusted old bytes at %d", off)
		}
	}
	for off := 2 * mb; off < FileSize; off += mb {
		if err := d.readCheckedBlock(key, size, false, off, dst); err != nil || !bytes.Equal(dst, s.data[off:off+mb]) {
			t.Fatalf("missing complete verified block at %d: %v", off, err)
		}
	}
}

func TestChecksWriteResidentWorkers(t *testing.T) {
	d := indexCache(t, t.TempDir())
	key := writeChecksKey
	const size = 3 * mb
	data := newSwarm(size).data
	RangeVerified = func(string, int, int64, int64) bool { return true }
	ReadVerified = func(hash string, id int, off int64, dst []byte) bool {
		return (id == key.FileIdx || id == 2) && hash == key.Hash && copy(dst, data[off:]) == len(dst)
	}
	useSizedChecksSource(d, data)
	raw := make([]byte, mb)
	d.WriteSizedChunk(key.Hash, key.FileIdx, raw, 0, size)
	waitFor(t, "head proof", func() bool { return exists(d.filePath(key.Hash, key.FileIdx) + checksSuffix) })
	assertWindowChecks(t, d, data, false)
	d.WriteTail(key.Hash, key.FileIdx, raw, size-mb, size)
	waitFor(t, "tail proof", func() bool { return exists(d.tailPath(key.Hash, key.FileIdx) + checksSuffix) })
	assertWindowChecks(t, d, data, true)
	next := tailJob{hash: key.Hash, fileID: 2, fileSize: size, path: d.tailPath(key.Hash, 2)}
	d.fillIndexTail(next)
	dst := make([]byte, mb)
	if err := d.readCheckedBlock(FileKey{next.hash, next.fileID}, size, true, 0, dst); err != nil || !bytes.Equal(dst, data[size-mb:]) {
		t.Fatalf("independent tail proof: %v", err)
	}
}

func TestChecksWriteRequiresVerifierAndSourceSize(t *testing.T) {
	d := indexCache(t, t.TempDir())
	key := writeChecksKey
	raw := make([]byte, mb)
	d.verifyBlocks = true
	d.WriteSizedChunk(key.Hash, key.FileIdx, raw, 0, mb)
	d.WriteTail(key.Hash, key.FileIdx, raw, 0, mb)
	RangeVerified = func(string, int, int64, int64) bool { t.Fatal("unsized write asked engine"); return false }
	ReadVerified = func(string, int, int64, []byte) bool { t.Fatal("unexpected resident request"); return false }
	d.WriteChunk(key.Hash, key.FileIdx, raw, 0)
	d.WriteSizedChunk(key.Hash, key.FileIdx, raw, mb, mb)
	if len(d.writeCh) != 0 || exists(d.filePath(key.Hash, key.FileIdx)) || exists(d.tailPath(key.Hash, key.FileIdx)) {
		t.Fatal("strict writer persisted unverifiable bytes")
	}
}

func TestChecksWriteOptionBound(t *testing.T) {
	old := DiskWarmup
	defer func() { DiskWarmup = old }()
	defer startInfo.Store(startInfo.Load())
	for _, opts := range []Options{
		{Dir: t.TempDir(), VerifyBlocks: true, HeadMB: 4097},
		{Dir: t.TempDir(), VerifyBlocks: true, TailMB: 1 << 60},
	} {
		InitDiskWarmup(opts)
		if DiskWarmup != nil {
			t.Fatal("oversized verification windows silently fell back")
		}
	}
}

func TestChecksWriteRoomIncludesCompanionReplacement(t *testing.T) {
	s := newSwarm(16 * mb)
	d := fillEnv(t, s)
	useSizedChecksSource(d, s.data)
	req := FillRequest{Key: writeChecksKey, FileSize: 16 * mb, RoomOnly: true, Policy: EvictNone}
	room := FileSize + TailWarmupSize + checksFootprint(FileSize) + checksFootprint(TailWarmupSize)
	d.sharedQuota.Store(room)
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("no space for staging the final tail proof: %v", err)
	}
	d.sharedQuota.Store(room + checksFootprint(TailWarmupSize))
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
}

func TestChecksWriteGuardBeforeVictims(t *testing.T) {
	for _, trigger := range []string{TriggerWarmAdd, TriggerCatchup} {
		for _, tc := range []struct {
			name  string
			extra int64
			fits  bool
		}{
			{"media only", 0, false},
			{"one byte short", 3*(tailPage+allocationMetadata) - 1, false},
			{"at peak", 3 * (tailPage + allocationMetadata), true},
		} {
			t.Run(trigger+"/"+tc.name, func(t *testing.T) {
				s := newSwarm(fillFile).allArrive()
				d := fillEnv(t, s)
				useSizedChecksSource(d, s.data)
				old := d.filePath(strings.Repeat("b", 40), 1)
				sparseFile(t, old, quota, time.Hour)
				setTotal(d, quota)
				peak := fillAllocationPeak(FileSize, TailWarmupSize, true, trigger == TriggerCatchup)
				d.allocation = testAllocationGuard(t, d.dir, peak+allocationMetadata+tc.extra)
				req := FillRequest{Key: writeChecksKey, FileSize: fillFile, Policy: EvictNeverPlayed, Trigger: trigger}
				res, err := d.FillWindows(req)
				if !tc.fits {
					if !errors.Is(err, ErrNoRoom) || res.Evicted != 0 || !exists(old) || s.requestCount()+s.fetchCount() != 0 {
						t.Fatalf("unsafe admission: %+v, %v", res, err)
					}
					return
				}
				if err != nil || res.Evicted != 1 || exists(old) || d.allocation.Snapshot().Refusals != 0 {
					t.Fatalf("guarded fill: %+v, %v", res, err)
				}
				assertWindowChecks(t, d, s.data, false)
				assertWindowChecks(t, d, s.data, true)
			})
		}
	}
}

func TestChecksWriteRoundedMediaAdmission(t *testing.T) {
	const size = mb + 1
	s := newSwarm(size).allArrive()
	d := fillEnv(t, s)
	useSizedChecksSource(d, s.data)
	allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }
	req := FillRequest{Key: writeChecksKey, FileSize: size, Policy: EvictNone, RoomOnly: true}
	d.sharedQuota.Store(2 * (size + tailPage))
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("unrounded head and tail admitted: %v", err)
	}
	d.sharedQuota.Store(2 * (fillBlockEnd(size) + tailPage))
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
	req.RoomOnly = false
	if _, err := d.FillWindows(req); err != nil || d.TrackedBytes() != d.QuotaBytes() {
		t.Fatalf("fill tracked %d of %d: %v", d.TrackedBytes(), d.QuotaBytes(), err)
	}
	assertWindowChecks(t, d, s.data, false)
	assertWindowChecks(t, d, s.data, true)
}

func TestChecksWriteGuardedHead(t *testing.T) {
	const size = 2 * mb
	data := newSwarm(size).data
	for _, tc := range []struct {
		name               string
		room, limit, chunk int64
		fits               bool
	}{
		{"media only", size + tailPage + 2*allocationMetadata, size + tailPage, size, false},
		{"combined lease", size + 2*tailPage + 3*allocationMetadata, size + tailPage, size, true},
		{"missing replacement", 4 * mb, size + tailPage, mb, false},
		{"two writes", 4 * mb, size + 2*tailPage, mb, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := indexCache(t, t.TempDir())
			FileSize = size
			d.verifyBlocks = true
			d.allocation = testAllocationGuard(t, d.dir, tc.room)
			d.sharedQuota.Store(tc.limit)
			key := writeChecksKey
			for off := int64(0); off < size; off += tc.chunk {
				d.processSizedWrite(key.Hash, key.FileIdx, data[off:off+tc.chunk], off, size, d.writeGeneration())
			}
			if !tc.fits {
				if exists(d.filePath(key.Hash, key.FileIdx)) {
					t.Fatal("created media without space for the staged proof")
				}
				return
			}
			assertWindowChecks(t, d, data, false)
		})
	}
}

func TestChecksWriteRefusesLinkedMedia(t *testing.T) {
	for _, writer := range []string{"head", "tail", "create"} {
		t.Run(writer, func(t *testing.T) {
			d := indexCache(t, t.TempDir())
			d.verifyBlocks = true
			key := writeChecksKey
			window := d.filePath(key.Hash, key.FileIdx)
			if writer == "tail" {
				window = d.tailPath(key.Hash, key.FileIdx)
			}
			sentinel := t.TempDir() + "/sentinel"
			if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(sentinel, window); err != nil {
				t.Fatal(err)
			}
			data := []byte("changed")
			size := int64(len(data))
			switch writer {
			case "head":
				d.processSizedWrite(key.Hash, key.FileIdx, data, 0, size, d.writeGeneration())
			case "tail":
				d.writeTail(key.Hash, key.FileIdx, data, 0, size)
			case "create":
				if f, err := d.openWindow(window, false); err == nil {
					_ = f.Close()
					t.Error("creation opened an existing file")
				}
			}
			got, err := os.ReadFile(sentinel)
			if err != nil || string(got) != "unchanged" || exists(window+checksSuffix) {
				t.Fatal("modified or sealed hard-linked media")
			}
		})
	}
}

func TestChecksWriteCoverageAvoidsLinkedTemp(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.verifyBlocks = true
	key := writeChecksKey
	path := d.tailPath(key.Hash, key.FileIdx)
	tmp := path + coverSuffix + ".tmp"
	sentinel := t.TempDir() + "/sentinel"
	if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(sentinel, tmp); err != nil {
		t.Fatal(err)
	}
	data := []byte("tail")
	d.writeTail(key.Hash, key.FileIdx, data, 0, int64(len(data)))
	got, err := os.ReadFile(sentinel)
	if err != nil || string(got) != "unchanged" || !exists(tmp) {
		t.Fatal("coverage publication modified an existing temporary alias")
	}
	if !exists(path + coverSuffix) {
		t.Fatal("coverage was not published")
	}
	assertWindowChecks(t, d, data, true)
}

func TestChecksWriteQueuedHeadRemoval(t *testing.T) {
	for _, when := range []string{"before drain", "guard unavailable", "during verification", "after admission", "own eviction"} {
		t.Run(when, func(t *testing.T) {
			dir := evictEnv(t).dir
			d := &DiskWarmupCache{dir: dir, indexDir: dir, writeCh: make(chan warmupWrite, 1)}
			key := writeChecksKey
			data := newSwarm(mb).data
			d.sharedQuota.Store(mb + tailPage)
			old := d.filePath(strings.Repeat("b", 40), 1)
			sparseFile(t, old, mb, time.Hour)
			setTotal(d, mb)
			RangeVerified = func(string, int, int64, int64) bool {
				if when == "during verification" {
					d.RemoveHash(key.Hash)
				}
				return true
			}
			ReadVerified = func(_ string, _ int, off int64, dst []byte) bool {
				return copy(dst, data[off:]) == len(dst)
			}
			useSizedChecksSource(d, data)
			OnEvicted = func([]Eviction) {
				if when == "after admission" {
					d.RemoveHash(key.Hash)
				}
			}
			d.WriteSizedChunk(key.Hash, key.FileIdx, data, 0, mb)
			beforeDrain := when == "before drain" || when == "guard unavailable"
			if beforeDrain {
				if len(d.writeCh) != 1 {
					t.Fatal("expected a pending head")
				}
				if when == "guard unavailable" {
					d.allocation = testAllocationGuard(t, dir, 4*mb)
					sample := d.allocation.sample
					d.allocation.sample = nil
					d.RemoveHash(key.Hash)
					d.allocation.sample = sample
				} else {
					d.RemoveHash(key.Hash)
				}
			}
			close(d.writeCh)
			d.writeWorker()
			if exists(old) != (beforeDrain || when == "during verification") {
				t.Fatal("unexpected victim selection")
			}
			if when == "own eviction" {
				assertWindowChecks(t, d, data, false)
			} else if path := d.filePath(key.Hash, key.FileIdx); exists(path) || exists(path+checksSuffix) {
				t.Fatal("stale worker recreated removed head")
			}
		})
	}
}

func TestChecksWriteRemoveDuringCopy(t *testing.T) {
	for _, writer := range []string{"tail", "index", "ordinary", "rolling"} {
		t.Run(writer, func(t *testing.T) {
			s := newSwarm(mb).allArrive()
			s.have[0] = true
			d := fillEnv(t, s)
			if writer == "tail" {
				d = manualCheckedQueue(d.dir, 1)
			}
			key := writeChecksKey
			useSizedChecksSource(d, s.data)
			read := d.readSizedVerified
			d.readSizedVerified = func(hash string, id int, size, off int64, dst []byte) bool {
				ok := read(hash, id, size, off, dst)
				d.RemoveHash(key.Hash)
				return ok
			}
			path := d.tailPath(key.Hash, key.FileIdx)
			switch writer {
			case "tail":
				d.WriteTail(key.Hash, key.FileIdx, s.data, 0, mb)
				close(d.writeCh)
				d.writeWorker()
				if d.removals.Load() == 0 {
					t.Fatal("tail copy was not attempted")
				}
			case "index":
				d.fillIndexTail(tailJob{hash: key.Hash, fileID: key.FileIdx, path: path, fileSize: mb})
			default:
				req := FillRequest{Key: key, FileSize: mb, Policy: EvictNeverPlayed}
				if writer == "rolling" {
					req.Trigger = TriggerCatchup
				}
				if _, err := d.FillWindows(req); !errors.Is(err, ErrEvicted) {
					t.Fatalf("removed fill: %v", err)
				}
			}
			for _, name := range []string{path, d.filePath(key.Hash, key.FileIdx)} {
				if exists(name) || exists(name+checksSuffix) {
					t.Fatal("removal between copy and commit was ignored")
				}
			}
		})
	}
}

func TestChecksWriteRefusesDisplacedDescriptor(t *testing.T) {
	for _, writer := range []string{"direct", "staged"} {
		t.Run(writer, func(t *testing.T) {
			s := newSwarm(2 * mb).allArrive()
			d := fillEnv(t, s)
			key := writeChecksKey
			path := d.filePath(key.Hash, key.FileIdx)
			old := bytes.Repeat([]byte{1}, int(mb))
			d.writeHeadLocked(path, 0, old)
			moved := t.TempDir() + "/moved"
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			replacement := bytes.Repeat([]byte{2}, int(mb))
			if err := os.WriteFile(path, replacement, 0600); err != nil {
				t.Fatal(err)
			}
			useSizedChecksSource(d, s.data)
			if writer == "direct" {
				d.processSizedWrite(key.Hash, key.FileIdx, s.data, 0, 2*mb, d.writeGeneration())
			} else {
				req := FillRequest{Key: key, FileSize: 2 * mb, Policy: EvictNone, Trigger: TriggerCatchup}
				if _, err := d.FillWindows(req); err == nil {
					t.Error("staged a displaced file")
				}
			}
			for name, want := range map[string][]byte{moved: old, path: replacement} {
				got, err := os.ReadFile(name)
				if err != nil || !bytes.Equal(got, want) || exists(path+checksSuffix) {
					t.Fatal("used the wrong descriptor after replacement")
				}
			}
		})
	}
}

func TestChecksWriteUnprovableGapsAfterRestart(t *testing.T) {
	for _, window := range []string{"head", "sparse tail"} {
		t.Run(window, func(t *testing.T) {
			const size = 4 * mb
			s := newSwarm(size).allArrive()
			d := fillEnv(t, s)
			FileSize, TailWarmupSize = 2*mb, 2*mb
			allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }
			key := writeChecksKey
			head, tail := d.filePath(key.Hash, key.FileIdx), d.tailPath(key.Hash, key.FileIdx)
			if window == "head" {
				d.writeHeadLocked(head, 0, s.data[:2*mb-1])
				d.writeTail(key.Hash, key.FileIdx, s.data[2*mb:], 2*mb, size)
			} else {
				d.writeHeadLocked(head, 0, s.data[:2*mb])
				for _, off := range []int64{2 * mb, 3 * mb} {
					d.writeTail(key.Hash, key.FileIdx, s.data[off:off+mb-1], off, size)
				}
			}
			d.closeHandle(head)
			d.closeHandle(tail)
			old := d.filePath(strings.Repeat("b", 40), 1)
			if err := os.WriteFile(old, s.data[:mb], 0600); err != nil {
				t.Fatal(err)
			}

			// The missing final bytes need no new media pages. No verified
			// prefix survived restart, so they cannot publish a check.
			restarted := &DiskWarmupCache{dir: d.dir, indexDir: d.dir}
			useSizedChecksSource(restarted, s.data)
			if total, _, _, err := restarted.scanAtStart(false); err != nil || total != 5*mb {
				t.Fatalf("restart total=%d err=%v", total, err)
			}
			restarted.sharedQuota.Store(5 * mb)
			req := FillRequest{Key: key, FileSize: size, Policy: EvictNone, RoomOnly: true}
			if _, err := restarted.FillWindows(req); err != nil {
				t.Errorf("no-growth fill refused: %v", err)
			}
			req.Policy, req.RoomOnly = EvictNeverPlayed, false
			res, err := restarted.FillWindows(req)
			if err != nil || res.Evicted != 0 || !exists(old) || exists(head+checksSuffix) || exists(tail+checksSuffix) {
				t.Fatalf("unprovable gaps charged a companion: %+v err=%v", res, err)
			}
			if window == "head" && res.HeadBytes != 1 || window == "sparse tail" && res.TailBytes != 2 {
				t.Fatalf("did not fill the missing bytes: %+v", res)
			}
		})
	}
}

func TestChecksWriteFragmentAdmission(t *testing.T) {
	for _, state := range []string{"live", "removed", "replaced", "staged"} {
		t.Run(state, func(t *testing.T) {
			const size = 2 * mb
			s := newSwarm(size).allArrive()
			d := fillEnv(t, s)
			FileSize, TailWarmupSize = mb, mb
			allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }
			key := writeChecksKey
			d.writeHeadLocked(d.filePath(key.Hash, key.FileIdx), 0, s.data[:mb])
			useSizedChecksSource(d, s.data)
			d.writeTail(key.Hash, key.FileIdx, s.data[mb:size-1], mb, size)
			d.sharedQuota.Store(2 * mb)
			req := FillRequest{Key: key, FileSize: size, Policy: EvictNone, RoomOnly: true}
			tail := d.tailPath(key.Hash, key.FileIdx)
			switch state {
			case "live":
				if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
					t.Fatalf("live prefix needs space for a companion: %v", err)
				}
				d.sharedQuota.Store(2*mb + checksFootprint(mb))
			case "removed":
				d.RemoveHash(strings.Repeat("b", 40))
			case "replaced":
				if err := os.Rename(tail, tail+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tail, s.data[mb:size-1], 0600); err != nil {
					t.Fatal(err)
				}
				d.closeHandle(tail)
			case "staged":
				req.Trigger = TriggerCatchup
			}
			if _, err := d.FillWindows(req); err != nil {
				t.Fatal(err)
			}
			req.RoomOnly = false
			if res, err := d.FillWindows(req); err != nil || res.TailBytes != 1 {
				t.Fatalf("last byte: %+v err=%v", res, err)
			}
			if state == "live" {
				assertWindowChecks(t, d, s.data, true)
			} else if exists(tail + checksSuffix) {
				t.Fatal("invalid prefix was trusted")
			}
		})
	}
}

func TestChecksWriteOwnEvictionPreservesCurrentPrefixes(t *testing.T) {
	for _, state := range []string{"live", "stale head"} {
		t.Run(state, func(t *testing.T) {
			const size = 2 * mb
			s := newSwarm(size).allArrive()
			d := fillEnv(t, s)
			FileSize, TailWarmupSize = mb, mb
			OnWarmupStateChange = nil
			allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }
			useSizedChecksSource(d, s.data)
			key := writeChecksKey
			d.processSizedWrite(key.Hash, key.FileIdx, s.data[:mb-1], 0, size, d.writeGeneration())
			if state == "stale head" {
				d.RemoveHash(strings.Repeat("d", 40))
			}
			d.writeTail(key.Hash, key.FileIdx, s.data[mb:size-1], mb, size)

			// Only the third file is eligible. The protected sibling's
			// fragment must still expire when the fill evicts the victim.
			other := FileKey{key.Hash, 2}
			d.writeTail(other.Hash, other.FileIdx, s.data[mb:size-1], mb, size)
			victim := d.filePath(strings.Repeat("b", 40), 1)
			d.writeHeadLocked(victim, 0, s.data[:mb])
			d.sharedQuota.Store(4 * mb)
			if d.TrackedBytes() != d.QuotaBytes() {
				t.Fatal("expected a full cache before publication")
			}
			res, err := d.FillWindows(FillRequest{
				Key: key, FileSize: size, Policy: EvictNeverPlayed,
				Protect: func(k FileKey) bool { return k == other },
			})
			if err != nil || res.Evicted != 1 || exists(victim) || res.HeadBytes != 1 || res.TailBytes != 1 {
				t.Fatalf("expected one eviction and both last bytes: %+v err=%v", res, err)
			}
			assertWindowChecks(t, d, s.data, true)
			if state == "live" {
				assertWindowChecks(t, d, s.data, false)
			} else if exists(d.filePath(key.Hash, key.FileIdx) + checksSuffix) {
				t.Fatal("revived an older head fragment")
			}
			d.writeTail(other.Hash, other.FileIdx, s.data[size-1:], size-1, size)
			if exists(d.tailPath(other.Hash, other.FileIdx) + checksSuffix) {
				t.Fatal("preserved an unrelated fragment")
			}
		})
	}
}
