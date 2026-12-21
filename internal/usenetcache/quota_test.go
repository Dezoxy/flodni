package usenetcache

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestSharedQuotaTransfer(t *testing.T) {
	var denied atomic.Bool
	guard := testGuard{take: func(int64) (func(bool), bool) { return func(bool) {}, !denied.Load() }}
	cache := openTestStore(t, t.TempDir(), 1<<20, guard)
	block := cache.disk.block
	idle := func() bool { return false }
	if cache.SetSharedQuota(0, false, nil) || !cache.SetSharedQuota(block, false, nil) {
		t.Fatal("failed to lend spare bytes")
	}
	payload := []byte("window")
	requireSave(t, cache, cacheKey(0), 0, payload)
	if !cache.SetSharedQuota(3*block, false, nil) {
		t.Fatal("failed to borrow")
	}
	requireSave(t, cache, cacheKey(1), 0, payload)
	requireSave(t, cache, cacheKey(2), 0, payload)
	before := cache.Stats()
	if before.UsedBytes != 3*block || before.LimitBytes != 3*block || before.Evictions != 0 {
		t.Fatal(before)
	}
	if cache.SetSharedQuota(block, false, idle) || cache.SetSharedQuota(block, true, nil) ||
		cache.SetSharedQuota(block, true, func() bool { return true }) {
		t.Fatal("unsafe reclaim")
	}
	denied.Store(true)
	if cache.SetSharedQuota(block, true, idle) || cache.Stats() != before {
		t.Fatal("guard refusal changed quota or evicted")
	}
	denied.Store(false)
	if !cache.SetSharedQuota(2*block, true, idle) {
		t.Fatal("failed to reclaim")
	}
	if got := cache.Stats(); got.UsedBytes != 2*block || got.LimitBytes != 2*block || got.Evictions != 1 {
		t.Fatal(got)
	}
	if _, _, ok := cache.Load(t.Context(), cacheKey(0)); ok {
		t.Fatal("oldest entry retained")
	}
	requireRecord(t, cache, cacheKey(1), 0, payload)
	requireRecord(t, cache, cacheKey(2), 0, payload)
}

func TestSharedQuotaInterrupt(t *testing.T) {
	cache := openTestStore(t, t.TempDir(), 1<<20, testGuard{})
	for i := byte(0); i < 3; i++ {
		requireSave(t, cache, cacheKey(i), 0, []byte("window"))
	}
	busy := func() bool { return cache.Stats().Evictions > 0 }
	if cache.SetSharedQuota(cache.disk.block, true, busy) {
		t.Fatal("reclaim continued through playback")
	}
	if got := cache.Stats(); got.LimitBytes != 1<<20 || got.Evictions != 1 {
		t.Fatal(got)
	}
}

func TestSharedQuotaChangedVictim(t *testing.T) {
	dir := t.TempDir()
	cache := openTestStore(t, dir, 1<<20, testGuard{})
	key := cacheKey(1)
	requireSave(t, cache, key, 0, []byte("window"))
	path := filepath.Join(dir, directoryName, entryName(key))
	if err := os.WriteFile(path, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if cache.SetSharedQuota(1, true, func() bool { return false }) {
		t.Fatal("removed changed victim")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "foreign" {
		t.Fatalf("changed file lost: %v", err)
	}
}

func TestSharedQuotaNoLateExpansion(t *testing.T) {
	var stall atomic.Bool
	release := make(chan struct{})
	guard := testGuard{take: func(int64) (func(bool), bool) {
		if stall.Load() {
			<-release
		}
		return func(bool) {}, true
	}}
	cache := openTestStore(t, t.TempDir(), 1<<20, guard)
	stall.Store(true)
	ok := cache.SetSharedQuota(2<<20, false, nil)
	close(release)
	if ok {
		t.Fatal("stalled expansion succeeded")
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	if got := cache.Stats().LimitBytes; got != 1<<20 {
		t.Fatalf("expanded after timeout to %d", got)
	}
	if cache.SetSharedQuota(2<<20, false, nil) {
		t.Fatal("expanded closed cache")
	}
}

func TestSharedQuotaRecoverBorrowedRecords(t *testing.T) {
	dir := t.TempDir()
	cache := openTestStore(t, dir, 1<<20, testGuard{})
	block := cache.disk.block
	for i := byte(0); i < 3; i++ {
		requireSave(t, cache, cacheKey(i), 0, []byte("window"))
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	cache = openTestStore(t, dir, block, testGuard{})
	if !cache.SetSharedQuota(2*block, false, nil) || cache.SetSharedQuota(block, false, nil) {
		t.Fatal("expected only upward correction of an overfull cache")
	}
	if got := cache.Stats(); got.LimitBytes != 2*block || got.UsedBytes != 3*block || got.Evictions != 0 {
		t.Fatal(got)
	}
}
