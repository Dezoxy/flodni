package daemon

import (
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/warmup"
)

func TestDashboardFilesystemObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var observer filesystemObserver
		stop := make(chan struct{})
		var calls atomic.Int32
		observe := func() (warmup.FilesystemStats, bool) {
			calls.Add(1)
			return warmup.FilesystemStats{CapacityBytes: 128, AvailableBytes: 32, FreeBytes: 64}, calls.Load() != 2
		}
		start := time.Now()
		if observer.snapshot(start) != nil {
			t.Fatal("reported before sampling")
		}
		go observer.run(observe, stop)
		synctest.Wait()
		if calls.Load() != 1 || observer.snapshot(start.Add(-1)) != nil || observer.snapshot(start.Add(90*time.Second+1)) != nil {
			t.Fatal("accepted a future or stale sample")
		}
		if got := observer.snapshot(start.Add(90 * time.Second)); got == nil || got.AgeSeconds != 90 || got.AvailableBytes != 32 || got.CapacityBytes != 128 || got.FreeBytes != 64 {
			t.Fatalf("unexpected sample at expiry: %+v", got)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if calls.Load() != 2 || observer.snapshot(time.Now()) != nil {
			t.Fatal("failed sample left old capacity visible")
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if calls.Load() != 3 || observer.snapshot(time.Now()) == nil {
			t.Fatal("observer failed to recover")
		}
		close(stop)
		synctest.Wait()
		time.Sleep(time.Minute)
		if calls.Load() != 3 || observer.snapshot(time.Now()) != nil {
			t.Fatal("observer did not stop and clear")
		}
	})
}

func TestDashboardFilesystemVerifiedVolume(t *testing.T) {
	mount := os.Getenv("TEST_EXT4_MOUNT")
	if mount == "" {
		t.Skip("set TEST_EXT4_MOUNT to a disposable Docker ext4 volume")
	}
	a := setupDashboardStorage(t)
	dir, err := os.MkdirTemp(mount, ".flodni-index-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(dir) }()
	a.cacheVolume = warmup.OpenAllocationGuard(dir, 2)
	defer func() { _ = a.cacheVolume.Close() }()
	if !a.cacheVolume.Counters().StartupVerified {
		t.Fatal("test requires a verified ext4 volume")
	}
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		var calls atomic.Int32
		go cacheFilesystem.run(func() (warmup.FilesystemStats, bool) {
			calls.Add(1)
			return warmup.FilesystemStats{CapacityBytes: 409600, AvailableBytes: 0, FreeBytes: 8192}, true
		}, stop)
		synctest.Wait()
		time.Sleep(3 * time.Second)
		for range 2 {
			cache, _ := dashboardStorageRows(t)
			volume := cache["volume"].(map[string]any)
			want := map[string]any{"capacity_bytes": float64(409600), "available_bytes": float64(0), "free_bytes": float64(8192), "age_seconds": float64(3)}
			if !reflect.DeepEqual(cache["filesystem"], want) || volume["used_bytes"] != nil || volume["limit_bytes"] != float64(2<<30) {
				t.Fatalf("filesystem and quota confused: %+v", cache)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("dashboard refresh initiated sampling")
		}
	})
}
