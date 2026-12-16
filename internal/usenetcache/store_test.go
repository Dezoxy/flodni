package usenetcache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/warmup"

	"golang.org/x/sys/unix"
)

type testGuard struct {
	valid func(*os.File) bool
	take  func(int64) (func(bool), bool)
}

func (g testGuard) MatchesUsenetIndex(file *os.File) bool {
	return g.valid == nil || g.valid(file)
}

func (g testGuard) ReserveUsenetMedia(size int64) (func(bool), bool) {
	if g.take != nil {
		return g.take(size)
	}
	return func(bool) {}, true
}

func cacheKey(value byte) [32]byte { return [32]byte{value} }

func openTestStore(t *testing.T, dir string, limit int64, guard testGuard) *Store {
	t.Helper()
	cache, err := openStore(dir, limit, guard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Error(err)
		}
	})
	return cache
}

func requireSave(t *testing.T, cache *Store, key [32]byte, offset int64, data []byte) {
	t.Helper()
	if !cache.Save(t.Context(), key, offset, data) {
		t.Fatalf("save failed: %+v", cache.Stats())
	}
}

func requireRecord(t *testing.T, cache *Store, key [32]byte, offset int64, data []byte) {
	t.Helper()
	gotOffset, got, ok := cache.Load(t.Context(), key)
	if !ok || gotOffset != offset || !bytes.Equal(data, got) {
		t.Fatalf("cache did not return expected record (%v, %d, %d)", ok, gotOffset, len(got))
	}
}

func TestStoreQuotaAndReplacement(t *testing.T) {
	dir := t.TempDir()
	cache := openTestStore(t, dir, 2*4096, testGuard{})
	if cache.disk.block != 4096 {
		t.Skip("quota fixture depends on 4 KiB allocation blocks")
	}
	key := cacheKey(1)
	payload := bytes.Repeat([]byte{7}, 3000)
	requireSave(t, cache, key, 100, payload)
	requireSave(t, cache, key, 110, payload[10:20])
	if cache.Save(t.Context(), key, 101, payload) {
		t.Fatal("shifted edge lost original coverage")
	}
	larger := bytes.Repeat([]byte{7}, 5000)
	if cache.Save(t.Context(), key, 100, larger) {
		t.Fatal("replacement spent existing bytes before staging")
	}
	requireRecord(t, cache, key, 100, payload)
	requireSave(t, cache, cacheKey(2), 0, payload)
	requireSave(t, cache, cacheKey(3), 0, payload)
	if _, _, hit := cache.Load(t.Context(), key); hit {
		t.Fatal("oldest entry was retained")
	}
	if got := cache.Stats(); got != (Stats{UsedBytes: 8192, LimitBytes: 8192, Hits: 1, Misses: 1, Writes: 3, Refusals: 2, Evictions: 1}) {
		t.Fatalf("quota accounting = %+v", got)
	}
	cache = openTestStore(t, t.TempDir(), 3*4096, testGuard{})
	requireSave(t, cache, key, 100, payload)
	requireSave(t, cache, key, 100, larger)
	requireRecord(t, cache, key, 100, larger)
	if got := cache.Stats(); got.UsedBytes != 8192 || got.Writes != 2 {
		t.Fatalf("replacement accounting = %+v", got)
	}
}

func TestStoreRestartCorruptionAndOwnedStages(t *testing.T) {
	dir := t.TempDir()
	key, invalid, stageKey := cacheKey(1), cacheKey(2), cacheKey(3)
	payload := []byte("synthetic edge")
	cache := openTestStore(t, dir, 64<<10, testGuard{})
	requireSave(t, cache, key, 37, payload)
	requireRecord(t, cache, key, 37, payload)
	if _, err := openStore(dir, 64<<10, testGuard{}); !errors.Is(err, errBusy) {
		t.Fatalf("duplicate writer = %v", err)
	}
	root := filepath.Join(dir, directoryName)
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ordinaryStage := stagePrefix + entryName(stageKey)
	unknownStage := stagePrefix + entryName(cacheKey(4))
	h := makeHeader(stageKey, record{offset: 10, data: payload})
	encoded := append(h[:], payload...)
	// An unrelated key must never be able to use a copied record.
	write(entryName(invalid), encoded)
	write(ordinaryStage, encoded)
	write(unknownStage, []byte("unmanaged file with a reserved-looking name"))
	changed := []byte("corrupted edge")
	h = makeHeader(key, record{offset: 37, data: payload})
	write(entryName(key), append(h[:], changed...))
	if _, _, hit := cache.Load(t.Context(), key); hit {
		t.Fatal("hot record survived a changed inode stamp")
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	cache = openTestStore(t, dir, 64<<10, testGuard{})
	if _, err := os.Stat(filepath.Join(root, ordinaryStage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("valid restart stage was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, unknownStage)); err != nil {
		t.Fatalf("unknown staged-looking file was removed: %v", err)
	}
	for _, bad := range [][32]byte{key, invalid} {
		if _, _, hit := cache.Load(t.Context(), bad); hit {
			t.Fatal("restarted cache served corrupt bytes")
		}
	}
	requireSave(t, cache, key, 37, payload)
	requireRecord(t, cache, key, 37, payload)
	if got := cache.Stats(); got.UsedBytes != 3*4096 || got.Corrupt < 2 {
		t.Fatalf("restart accounting = %+v", got)
	}
}

func TestStoreConfinesDirectoryAndFiles(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if _, err := Open(dir, 4096, nil); !errors.Is(err, errUnavailable) {
		t.Fatalf("nil guard was accepted: %v", err)
	}
	if _, err := openStore(dir, 4096, testGuard{valid: func(*os.File) bool { return false }}); !errors.Is(err, errUnavailable) {
		t.Fatalf("different index accepted: %v", err)
	}
	leaf := filepath.Join(dir, directoryName)
	if _, err := os.Stat(leaf); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("guard failure created a directory: %v", err)
	}
	if err := os.Symlink(outside, leaf); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(dir, 4096, testGuard{}); !errors.Is(err, errUnavailable) {
		t.Fatalf("child symlink accepted: %v", err)
	}
	if err := os.Remove(leaf); err != nil {
		t.Fatal(err)
	}
	cache := openTestStore(t, dir, 64<<10, testGuard{})
	key, hard := cacheKey(1), cacheKey(2)
	foreign := filepath.Join(outside, "unrelated")
	if err := os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(leaf, entryName(key))); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(foreign, filepath.Join(leaf, entryName(hard))); err != nil {
		t.Fatal(err)
	}
	for _, blocked := range [][32]byte{key, hard} {
		if cache.Save(t.Context(), blocked, 0, []byte("overwrite")) {
			t.Fatal("overwrote a symlink or hard link")
		}
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" {
		t.Fatalf("foreign file changed: %v", err)
	}
	if err := os.Rename(leaf, leaf+"-moved"); err != nil {
		t.Fatal(err)
	}
	if cache.Save(t.Context(), cacheKey(3), 0, []byte("new edge")) {
		t.Fatal("wrote to a detached cache directory")
	}
}

func TestStoreGuardAndConcurrency(t *testing.T) {
	var mode atomic.Int32
	start, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	guard := testGuard{take: func(peak int64) (func(bool), bool) {
		switch {
		case peak != 0 && mode.Load() == 1:
			return nil, false
		case peak != 0 && mode.Load() == 2:
			once.Do(func() { close(start) })
			<-unblock
		}
		return func(bool) {}, true
	}}
	cache := openTestStore(t, t.TempDir(), 64<<10, guard)
	requireSave(t, cache, cacheKey(1), 0, []byte("saved before refusal"))
	mode.Store(1)
	if cache.Save(t.Context(), cacheKey(2), 0, []byte("refused")) {
		t.Fatal("aggregate reservation denied but write succeeded")
	}
	requireRecord(t, cache, cacheKey(1), 0, []byte("saved before refusal"))
	mode.Store(2)
	var release sync.Once
	defer release.Do(func() { close(unblock) })
	done := make(chan bool, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	go func() { done <- cache.Save(ctx, cacheKey(2), 0, []byte("blocked")) }()
	select {
	case <-start:
	case <-time.After(time.Second):
		t.Fatal("save never reached stalled disk simulation")
	}
	var concurrent sync.WaitGroup
	for i := 0; i < 32; i++ {
		concurrent.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, _, ok := cache.Load(ctx, cacheKey(1)); ok {
				t.Error("loaded past stalled disk worker")
			}
			if cache.Save(ctx, cacheKey(3), 0, []byte("bounded")) {
				t.Error("save escaped stalled disk worker")
			}
		})
	}
	all := make(chan struct{})
	go func() { concurrent.Wait(); close(all) }()
	select {
	case <-all:
	case <-time.After(time.Second):
		t.Fatal("cache callers blocked while disk worker was stalled")
	}
	if <-done {
		t.Fatal("timed-out save was reported as stored")
	}
	if len(cache.jobs) > queueSize || cache.Stats().Writes != 1 {
		t.Fatalf("unexpected outstanding work or writes: %+v", cache.Stats())
	}
	if err := cache.Close(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled close = %v", err)
	}
	if _, err := openStore(cache.disk.indexPath, 64<<10, testGuard{}); !errors.Is(err, errBusy) {
		t.Fatalf("closing store released a lock still in use: %v", err)
	}
	release.Do(func() { close(unblock) })
	select {
	case <-cache.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not exit after disk became responsive")
	}
	cache = openTestStore(t, cache.disk.indexPath, 64<<10, testGuard{})
	if _, _, ok := cache.Load(t.Context(), cacheKey(2)); ok {
		t.Fatal("expired reservation published an edge")
	}
}

func TestStoreFullTailWithCallerDeadline(t *testing.T) {
	guard := testGuard{take: func(peak int64) (func(bool), bool) {
		if peak != 0 {
			time.Sleep(2 * readWait)
		}
		return func(bool) {}, true
	}}
	cache := openTestStore(t, t.TempDir(), 16<<20, guard)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	payload := bytes.Repeat([]byte{9}, maxData)
	key := cacheKey(1)
	if !cache.Save(ctx, key, 100, payload) {
		t.Fatal("full tail could not use its caller deadline")
	}
	requireRecord(t, cache, key, 100, payload)
	if cache.Save(ctx, cacheKey(2), 0, append(payload, 9)) ||
		cache.Save(ctx, cacheKey(2), -1, []byte{9}) ||
		cache.Save(ctx, cacheKey(2), 1<<63-1, []byte{9}) {
		t.Fatal("invalid range was accepted")
	}
}

func TestStoreVerifiedExt4(t *testing.T) {
	mount := os.Getenv("FLODNI_TEST_EXT4_MOUNT")
	if mount == "" {
		t.Skip("set FLODNI_TEST_EXT4_MOUNT to a disposable dedicated ext4 mount")
	}
	index, err := os.MkdirTemp(mount, "usenetcache-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(index); err != nil {
			t.Error(err)
		}
	})
	var fs unix.Statfs_t
	if err := unix.Statfs(index, &fs); err != nil {
		t.Fatal(err)
	}
	quotaGiB := int64((fs.Blocks-fs.Bfree)*uint64(fs.Frsize)>>30) + 2
	guard := warmup.OpenAllocationGuard(index, quotaGiB)
	defer func() { _ = guard.Close() }()
	cache, err := Open(index, 64<<10, guard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	key := cacheKey(1)
	requireSave(t, cache, key, 0, []byte("verified ext4 fixture"))
	requireRecord(t, cache, key, 0, []byte("verified ext4 fixture"))
}

func BenchmarkStoreSerial128KiB(b *testing.B) {
	for _, test := range []struct {
		name string
		cold bool
	}{{"hot", false}, {"forced-rehash", true}} {
		b.Run(test.name, func(b *testing.B) {
			cache, err := openStore(b.TempDir(), 16<<20, testGuard{})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := cache.Close(); err != nil {
					b.Error(err)
				}
			})
			const segmentSize = 128 << 10
			payload := bytes.Repeat([]byte{9}, 4<<20)
			window := make([]byte, segmentSize)
			key := cacheKey(1)
			if !cache.Save(b.Context(), key, 0, payload) {
				b.Fatal("setup failed")
			}
			b.ReportAllocs()
			b.SetBytes(segmentSize)
			for i := 0; b.Loop(); i++ {
				if test.cold {
					// The prior reply has arrived and the next job is
					// unsent, so the worker is idle at this point.
					cache.disk.hot = [2]hotRecord{}
				}
				start := i % (len(payload) / segmentSize) * segmentSize
				_, data, ok := cache.Load(b.Context(), key)
				if !ok || copy(window, data[start:start+segmentSize]) != segmentSize {
					b.Fatal("benchmark lost its synthetic cache record")
				}
			}
		})
	}
}

func TestStoreDefersEvictionUntilWrite(t *testing.T) {
	dir := t.TempDir()
	cache := openTestStore(t, dir, 3*4096, testGuard{})
	if cache.disk.block != 4096 {
		t.Skip("quota fixture depends on 4 KiB allocation blocks")
	}
	payload := []byte("cache entry")
	for _, id := range []byte{1, 2, 3} {
		requireSave(t, cache, cacheKey(id), 0, payload)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	var reservations atomic.Int32
	guard := testGuard{take: func(int64) (func(bool), bool) {
		reservations.Add(1)
		return func(bool) {}, true
	}}
	cache = openTestStore(t, dir, 2*4096, guard)
	if got := cache.Stats(); got.UsedBytes != 3*4096 || got.Evictions != 0 || reservations.Load() != 0 {
		t.Fatalf("reopening pruned or miscounted existing entries: %+v", got)
	}
	requireRecord(t, cache, cacheKey(1), 0, payload)
	requireSave(t, cache, cacheKey(4), 0, payload)
	if got := cache.Stats(); got.UsedBytes != 2*4096 || got.Evictions != 2 || reservations.Load() != 1 {
		t.Fatalf("write failed to make staging room: %+v", got)
	}
}
