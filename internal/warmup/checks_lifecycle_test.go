package warmup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const lifecycleHash = "0123456789abcdef0123456789abcdef01234567"

// Simulate a restart after verification has been switched off. Even unreadable
// metadata consumes space, but it never counts as another media file.
func TestChecksLifecycleRestart(t *testing.T) {
	d := evictEnv(t)
	head := d.filePath(lifecycleHash, 1)
	tail := d.tailPath(lifecycleHash, 1)
	residue := d.filePath(lifecycleHash, 2)
	orphan := d.tailPath(lifecycleHash, 3) + ".checks"
	for _, path := range []string{head, tail} {
		sparseFile(t, path, mb, time.Hour)
		sparseFile(t, path+".checks", 4096, time.Minute)
	}
	if err := os.WriteFile(tail+coverSuffix, []byte(`{"tail_start":2097152,"tail_len":1048576,"spans":[[0,1048576]]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{residue, residue + ".checks", orphan} {
		sparseFile(t, path, 4096, time.Hour)
	}
	unknown := []string{
		d.filePath("other", 1) + ".checks", d.filePath(lifecycleHash, 0) + ".checks",
		d.filePath(strings.ToUpper(lifecycleHash), 1) + ".checks",
		filepath.Join(d.dir, lifecycleHash+"-01.warmup.checks"),
		filepath.Join(d.dir, fillStagePrefix+"unrelated.checks"),
	}
	for _, path := range unknown {
		denseFile(t, path, 32)
	}
	link := d.filePath(lifecycleHash, 4) + ".checks"
	if err := os.Symlink(unknown[0], link); err != nil {
		t.Fatal(err)
	}
	total, dropped, residues, err := d.scanAtStart(false)
	if err != nil || dropped != 0 || residues != 1 || total != 2*mb+8192 || d.ledger[head+".checks"] != 4096 ||
		d.ledger[tail+".checks"] != 4096 || exists(residue+".checks") || exists(orphan) {
		t.Fatalf("scan: bytes=%d drops=%d residues=%d err=%v ledger=%v", total, dropped, residues, err, d.ledger)
	}
	d.removeHashFiles(lifecycleHash[:4])
	if !exists(head + ".checks") {
		t.Fatal("partial hash matched a companion")
	}
	d.removeHashFiles(lifecycleHash)
	if d.TrackedBytes() != 0 || exists(head+".checks") || exists(tail+".checks") {
		t.Fatalf("hash removal left %d bytes", d.TrackedBytes())
	}
	for _, path := range append(unknown, link) {
		if !exists(path) {
			t.Errorf("removed unrelated entry %s", filepath.Base(path))
		}
	}
}

func TestChecksLifecycleLegacyUntouched(t *testing.T) {
	d := &DiskWarmupCache{dir: t.TempDir()}
	orphan := d.filePath(lifecycleHash, 1) + ".checks"
	denseFile(t, orphan, 4096)
	if n, _, _, err := d.scanAtStart(false); err != nil || n != 0 {
		t.Fatalf("legacy scan: %d bytes, %v", n, err)
	}
	d.removeHashFiles(lifecycleHash)
	if got := d.EvictTo(0); got != (EvictResult{}) || !exists(orphan) {
		t.Fatalf("legacy cleanup touched companion: %+v", got)
	}
}

func TestChecksLifecycleDropRange(t *testing.T) {
	d := evictEnv(t)
	head, tail := d.filePath(lifecycleHash, 1), d.tailPath(lifecycleHash, 1)
	for _, path := range []string{head, tail} {
		sparseFile(t, path, mb, time.Hour)
		sparseFile(t, path+".checks", 4096, time.Hour)
		d.credit(path, mb)
		d.credit(path+".checks", 4096)
	}
	d.DropRange(lifecycleHash, 1, mb/2, 3*mb, 3*mb)
	if exists(tail+".checks") || !exists(head+".checks") || d.TrackedBytes() != mb/2+4096 {
		t.Fatalf("partial cut or tail drop: %v", d.ledger)
	}
	d.DropRange(lifecycleHash, 1, 0, 1, 3*mb)
	if exists(head+".checks") || d.TrackedBytes() != 0 {
		t.Fatalf("full cut: %v", d.ledger)
	}
}

func TestChecksLifecycleReclaim(t *testing.T) {
	for _, mode := range []string{"file", "quota", "shared"} {
		t.Run(mode, func(t *testing.T) {
			d := evictEnv(t)
			key := FileKey{Hash: lifecycleHash, FileIdx: 1}
			head := d.filePath(key.Hash, 1)
			sparseFile(t, head, mb, time.Hour)
			sparseFile(t, head+".checks", 4096, time.Minute)
			d.credit(head, mb)
			d.credit(head+".checks", 4096)
			const total = mb + 4096
			oldOpen := IsOpen
			t.Cleanup(func() { IsOpen = oldOpen })
			unprotected := func(FileKey) bool { return false }
			IsOpen, IsPlayed = unprotected, unprotected
			before := CounterStats()
			switch mode {
			case "file":
				if n, reason := d.InspectFileEviction(key, nil); n != total || reason != "" || !exists(head+".checks") {
					t.Fatalf("preview = %d, %q", n, reason)
				}
				if n, reason := d.EvictFile(key, nil); n != total || reason != "" {
					t.Fatalf("eviction = %d, %q", n, reason)
				}
			case "quota":
				if got := d.EvictTo(mb); got.Files != 1 || got.Bytes != total {
					t.Fatalf("eviction = %+v", got)
				}
			case "shared":
				d.allocation = testAllocationGuard(t, d.dir, quota)
				if d.SetSharedQuota(mb, true, func(FileKey) bool { return true }) || !exists(head+".checks") {
					t.Fatal("removed a protected companion")
				}
				if !d.SetSharedQuota(mb, true, unprotected) {
					t.Fatal("shared reclaim failed")
				}
			}
			after := CounterStats()
			if d.TrackedBytes() != 0 || len(d.ledger) != 0 || exists(head) || exists(head+".checks") ||
				after.EvictedHeads-before.EvictedHeads != 1 || after.EvictedHeadBytes-before.EvictedHeadBytes != total {
				t.Fatalf("reclaim: ledger=%v before=%+v after=%+v", d.ledger, before, after)
			}
		})
	}
}

func TestChecksLifecycleFailureKeepsCharge(t *testing.T) {
	d := evictEnv(t)
	head := d.filePath(lifecycleHash, 1)
	checks := head + checksSuffix
	sparseFile(t, head, mb, time.Hour)
	sparseFile(t, checks, 4096, time.Hour)
	// Replace a companion after the walk. Even as root, cleanup must
	// refuse the link and report only the bytes actually reclaimed.
	saved := filepath.Join(d.dir, "saved")
	IsPlayed = func(FileKey) bool {
		if err := os.Rename(checks, saved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(saved, checks); err != nil {
			t.Fatal(err)
		}
		return false
	}
	got := d.EvictTo(0)
	if got.Files != 1 || got.Bytes != mb || got.TotalAfter != 4096 || d.ledger[checks] != 4096 || !exists(checks) {
		t.Fatalf("failed cleanup: %+v ledger=%v", got, d.ledger)
	}
}

func TestChecksLifecycleUnavailableGuard(t *testing.T) {
	d := evictEnv(t)
	d.allocation = testAllocationGuard(t, d.dir, quota)
	d.allocation.sample = func() (allocationStats, error) { return allocationStats{}, os.ErrPermission }
	orphan := d.filePath(lifecycleHash, 1) + checksSuffix
	denseFile(t, orphan, 4096)
	if n, _, _, err := d.scanAtStart(false); err != nil || n != 4096 {
		t.Fatalf("scan: bytes=%d error=%v", n, err)
	}
	d.removeHashFiles(lifecycleHash)
	if got := d.EvictTo(0); got.TotalAfter != 4096 || got.Files != 0 || !exists(orphan) {
		t.Fatalf("changed unavailable cache: %+v", got)
	}
}

func TestChecksLifecycleHardlinkKeepsCharge(t *testing.T) {
	d := evictEnv(t)
	key := FileKey{Hash: lifecycleHash, FileIdx: 1}
	head := d.filePath(key.Hash, key.FileIdx)
	checks := head + checksSuffix
	other := filepath.Join(d.dir, "other")
	denseFile(t, other, 4096)
	if err := os.Link(other, checks); err != nil {
		t.Fatal(err)
	}
	if total, _, _, err := d.scanAtStart(false); err != nil || total != 4096 || !exists(checks) {
		t.Fatalf("orphan should remain charged: %d bytes, %v", total, err)
	}
	sparseFile(t, head, mb, time.Hour)
	d.credit(head, mb)
	oldOpen := IsOpen
	t.Cleanup(func() { IsOpen = oldOpen })
	IsOpen = func(FileKey) bool { return false }
	IsPlayed = func(FileKey) bool { return false }
	if n, reason := d.InspectFileEviction(key, nil); n != 0 || reason != "cache_window_unavailable" {
		t.Fatalf("linked companion in preview: %d, %q", n, reason)
	}
	d.allocation = testAllocationGuard(t, d.dir, quota)
	if d.SetSharedQuota(1, true, func(FileKey) bool { return false }) || !exists(head) {
		t.Fatal("shared reclaim counted a linked companion as eligible")
	}
	if got := d.EvictTo(0); got.Bytes != mb || got.TotalAfter != 4096 || !exists(checks) || !exists(other) {
		t.Fatalf("linked companion counted as reclaimed: %+v", got)
	}
	d.removeHashFiles(key.Hash)
	if d.TrackedBytes() != 4096 || !exists(checks) || !exists(other) {
		t.Fatal("hash removal touched linked companion")
	}
}
