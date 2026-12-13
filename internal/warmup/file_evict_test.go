package warmup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileEvictionRechecksProtectionAndKeepsSibling(t *testing.T) {
	d := evictEnv(t)
	key := FileKey{Hash: "0123456789abcdef0123456789abcdef01234567", FileIdx: 1}
	head, tail := d.filePath(key.Hash, key.FileIdx), d.tailPath(key.Hash, key.FileIdx)
	sibling := d.filePath(key.Hash, 2)
	for _, path := range []string{head, tail, sibling} {
		sparseFile(t, path, mb, time.Minute)
		d.credit(path, mb)
	}
	oldOpen := IsOpen
	t.Cleanup(func() { IsOpen = oldOpen })
	open, played, filling := false, false, false
	IsOpen = func(FileKey) bool { return open }
	IsPlayed = func(FileKey) bool { return played }
	fill := func(FileKey) bool { return filling }
	observed := []Eviction{}
	OnEvicted = func(events []Eviction) { observed = append(observed, events...) }
	if _, reason := d.EvictFile(FileKey{Hash: "../outside", FileIdx: 1}, fill); reason != "invalid_cache_key" {
		t.Fatalf("invalid cache key returned %q", reason)
	}
	if bytes, reason := d.InspectFileEviction(key, fill); bytes != 2*mb || reason != "" || !exists(head) || len(observed) != 0 {
		t.Fatalf("preview = %d %q, evictions %d", bytes, reason, len(observed))
	}
	for _, protect := range []*bool{&open, &played, &filling} {
		*protect = true
		if bytes, reason := d.EvictFile(key, fill); bytes != 0 || reason != "file_protected" {
			t.Fatalf("protected eviction = %d %q", bytes, reason)
		}
		*protect = false
	}
	if bytes, reason := d.EvictFile(key, fill); bytes != 2*mb || reason != "" {
		t.Fatalf("eviction = %d %q", bytes, reason)
	}
	if exists(head) || exists(tail) || !exists(sibling) || d.TrackedBytes() != mb {
		t.Fatalf("wrong windows or ledger after eviction (%d bytes)", d.TrackedBytes())
	}
	if len(observed) != 1 || observed[0].Key != key {
		t.Fatalf("eviction marks = %+v", observed)
	}
}

func TestFileEvictionRefusesCacheWindowSymlinks(t *testing.T) {
	d := evictEnv(t)
	key := FileKey{Hash: "0123456789abcdef0123456789abcdef01234567", FileIdx: 1}
	head, tail := d.filePath(key.Hash, key.FileIdx), d.tailPath(key.Hash, key.FileIdx)
	external := filepath.Join(t.TempDir(), "outside")
	sparseFile(t, external, mb, time.Minute)
	sparseFile(t, tail, mb, time.Minute)
	if err := os.Symlink(external, head); err != nil {
		t.Fatal(err)
	}
	oldOpen := IsOpen
	t.Cleanup(func() { IsOpen = oldOpen })
	IsOpen = func(FileKey) bool { return false }
	IsPlayed = func(FileKey) bool { return false }
	if _, reason := d.EvictFile(key, nil); reason != "cache_window_unavailable" {
		t.Fatalf("unexpected result with symlink: %q", reason)
	}
	if !exists(head) || !exists(tail) || !exists(external) {
		t.Fatal("refusal changed the cache or external window")
	}
}
