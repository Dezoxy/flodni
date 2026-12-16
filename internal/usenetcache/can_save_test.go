package usenetcache

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanSaveAdvisesWithoutChangingRecords(t *testing.T) {
	dir := t.TempDir()
	var reserved, settled atomic.Int64
	guard := testGuard{take: func(peak int64) (func(bool), bool) {
		reserved.Add(peak)
		return func(clean bool) {
			if clean {
				settled.Add(peak)
			}
		}, true
	}}
	cache := openTestStore(t, dir, 2*4096, guard)
	if cache.disk.block != 4096 {
		t.Skip("quota fixture depends on 4 KiB allocation blocks")
	}
	first, next, absent := cacheKey(1), cacheKey(2), cacheKey(3)
	payload := bytes.Repeat([]byte{7}, 3000)
	requireSave(t, cache, first, 100, payload)
	requireSave(t, cache, next, 200, payload)
	before := cache.Stats()
	for _, tc := range []struct {
		name           string
		key            [32]byte
		offset, length int64
		want           bool
		charge         int64
	}{
		{"existing subset", first, 110, 10, true, 0},
		{"exact existing", first, 100, 3000, true, 0},
		{"shifted window", first, 101, 3000, false, 0},
		{"replacement needs existing block and staging", first, 100, 5000, false, 0},
		{"larger replacement fits with rollover", first, 100, 3500, true, 4096},
		{"new record fits with rollover", absent, 0, 3000, true, 4096},
		{"new larger record fits by evicting both", absent, 0, 5000, true, 8192},
		{"record exceeds disk quota", absent, 0, 9000, false, 0},
		{"empty", absent, 0, 0, false, 0},
		{"oversized window", absent, 0, maxData + 1, false, 0},
		{"negative offset", absent, -1, 1, false, 0},
		{"overflowing range", absent, math.MaxInt64, 1, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reserved.Store(0)
			settled.Store(0)
			if got := cache.CanSave(t.Context(), tc.key, tc.offset, tc.length); got != tc.want {
				t.Fatalf("CanSave = %t, want %t", got, tc.want)
			}
			if reserved.Load() != tc.charge || settled.Load() != tc.charge {
				t.Fatalf("probed %d bytes and settled %d, want %d", reserved.Load(), settled.Load(), tc.charge)
			}
			if got := cache.Stats(); got != before {
				t.Fatalf("advisory changed metrics: got %+v, want %+v", got, before)
			}
		})
	}
	requireRecord(t, cache, first, 100, payload)
	requireRecord(t, cache, next, 200, payload)
	if _, err := os.Stat(filepath.Join(dir, directoryName, entryName(absent))); !os.IsNotExist(err) {
		t.Fatal("probe published a new record")
	}
	requireSave(t, cache, absent, 0, payload)
	if _, _, ok := cache.Load(t.Context(), first); ok {
		t.Fatal("real save did not retain the existing oldest-first eviction policy")
	}
}

func TestCanSaveRefusesUnavailableOrChangedTargets(t *testing.T) {
	key := cacheKey(1)
	var disabled *Store
	if disabled.CanSave(t.Context(), key, 0, 100) || (&Store{}).CanSave(t.Context(), key, 0, 100) {
		t.Fatal("disabled store could save")
	}
	dir := t.TempDir()
	var deny atomic.Bool
	var checks atomic.Int64
	guard := testGuard{take: func(peak int64) (func(bool), bool) {
		checks.Add(1)
		return func(bool) {}, peak == 0 || !deny.Load()
	}}
	cache := openTestStore(t, dir, 64<<10, guard)
	requireSave(t, cache, key, 0, []byte("owned"))
	before := cache.Stats()
	deny.Store(true)
	if cache.CanSave(t.Context(), cacheKey(2), 0, 100) {
		t.Fatal("probe accepted a refused aggregate allocation")
	}
	deny.Store(false)
	canceled, stop := context.WithCancel(t.Context())
	stop()
	previousChecks := checks.Load()
	if cache.CanSave(canceled, cacheKey(2), 0, 100) || checks.Load() != previousChecks {
		t.Fatal("canceled probe reached the aggregate guard")
	}
	leaf := filepath.Join(dir, directoryName)
	if err := os.Chmod(filepath.Join(leaf, entryName(key)), 0400); err != nil {
		t.Fatal(err)
	}
	if cache.CanSave(t.Context(), key, 0, 100) || cache.CanSave(t.Context(), key, 1, 2) {
		t.Fatal("probe accepted a changed target")
	}
	if err := os.Symlink(filepath.Join(dir, "foreign"), filepath.Join(leaf, entryName(cacheKey(2)))); err != nil {
		t.Fatal(err)
	}
	if cache.CanSave(t.Context(), cacheKey(2), 0, 100) {
		t.Fatal("probe accepted a foreign target")
	}
	if err := os.Chmod(leaf, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(leaf, 0700) })
	if cache.CanSave(t.Context(), cacheKey(3), 0, 100) || cache.Stats() != before {
		t.Fatal("probe accepted an unwritable directory or counted a refusal")
	}
	if err := cache.Close(); err != nil || cache.CanSave(t.Context(), cacheKey(3), 0, 100) {
		t.Fatalf("closed store accepted a probe: %v", err)
	}
}

func TestCanSaveCountsNonEvictableBytes(t *testing.T) {
	dir := t.TempDir()
	cache := openTestStore(t, dir, 2*4096, testGuard{})
	if cache.disk.block != 4096 {
		t.Skip("quota fixture depends on 4 KiB allocation blocks")
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	for _, key := range [][32]byte{cacheKey(1), cacheKey(2)} {
		name := filepath.Join(dir, directoryName, entryName(key))
		if err := os.WriteFile(name, bytes.Repeat([]byte{9}, 3000), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cache = openTestStore(t, dir, 2*4096, testGuard{})
	before := cache.Stats()
	if before.UsedBytes != before.LimitBytes || cache.CanSave(t.Context(), cacheKey(3), 0, 100) || cache.Stats() != before {
		t.Fatalf("probe treated charged, unidentified records as evictable: %+v", cache.Stats())
	}
}

func TestCanSaveReturnsWhileWorkerIsStalled(t *testing.T) {
	started, unblock := make(chan struct{}), make(chan struct{})
	var release sync.Once
	guard := testGuard{take: func(peak int64) (func(bool), bool) {
		if peak > 0 {
			close(started)
			<-unblock
		}
		return func(bool) {}, true
	}}
	cache := openTestStore(t, t.TempDir(), 64<<10, guard)
	defer release.Do(func() { close(unblock) })
	before := cache.Stats()
	done := make(chan bool, 1)
	go func() { done <- cache.CanSave(t.Context(), cacheKey(1), 0, 100) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("probe did not reach the simulated stalled guard")
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	for range queueSize {
		cache.jobs <- job{ctx: canceled}
	}
	if cache.CanSave(t.Context(), cacheKey(2), 0, 100) {
		t.Fatal("saturated queue admitted a probe")
	}
	select {
	case got := <-done:
		if got || cache.Stats() != before {
			t.Fatal("stalled probe returned success or changed metrics")
		}
	case <-time.After(time.Second):
		t.Fatal("stalled probe exceeded the bounded caller wait")
	}
}
