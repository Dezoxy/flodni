package warmup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func freshRepairBudget(t *testing.T) {
	t.Helper()
	reset := func() {
		repairRetries.mu.Lock()
		repairRetries.next = time.Time{}
		repairRetries.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func TestReadCheckedRepairRetry(t *testing.T) {
	for _, mode := range []string{"transient", "persistent", "partial", "full", "near deadline", "pressure", "proof publication"} {
		t.Run(mode, func(t *testing.T) {
			freshRepairBudget(t)
			x := newCheckFixture(t, 512, false)
			if _, err := x.f.Write(make([]byte, 512)); err != nil {
				t.Fatal(err)
			}
			// Enough physical room for one permit, but not a second one.
			guard := testAllocationGuard(t, x.d.dir, 40<<10)
			x.d.allocation = guard
			ctx := t.Context()
			if mode == "near deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 750*time.Millisecond)
				defer cancel()
			}
			if mode == "pressure" {
				if !repairRetries.try(time.Now()) {
					t.Fatal("failed to hold retry permit")
				}
				defer func() { repairRetries.finish(time.Now()) }()
			}
			payload := bytes.Repeat([]byte{7}, 512)
			writes, fetches := 0, 0
			var scratch []byte
			x.d.checked.writeAt = func(f *os.File, data []byte, off int64) (int, error) {
				writes++
				switch mode {
				case "partial":
					n, err := f.WriteAt(data[:3], off)
					if err != nil {
						t.Error(err)
					}
					return n, syscall.EIO
				case "full":
					return 0, syscall.ENOSPC
				case "proof publication":
					n, err := f.WriteAt(data, off)
					if e := os.WriteFile(x.path+checksSuffix, []byte("new"), 0600); e != nil {
						t.Error(e)
					}
					return n, err
				}
				if writes == 1 || mode == "persistent" {
					clear(scratch) // the source callback retained its own slice
					return 0, syscall.EIO
				}
				return f.WriteAt(data, off)
			}
			dst := make([]byte, len(payload))
			n, disk, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error {
				fetches++
				scratch = b
				copy(b, payload)
				return nil
			})
			if err != nil || n != len(dst) || disk != (CheckedOrigins{}) || !bytes.Equal(dst, payload) || fetches != 1 {
				t.Fatalf("verified read n=%d fetches=%d err=%v", n, fetches, err)
			}
			var want RepairStats
			switch mode {
			case "transient":
				want.Attempts, want.Saved = 1, 1
			case "persistent":
				want.Attempts, want.Failed, want.Write = 1, 1, 1
			case "near deadline", "pressure":
				want.Skipped, want.Write = 1, 1
			case "partial":
				want.Write = 1
			case "full":
				want.Capacity = 1
			case "proof publication":
				want.Proof = 1
				if raw, err := os.ReadFile(x.path + checksSuffix); err != nil || string(raw) != "new" {
					t.Fatal("overwrote a changed proof")
				}
			}
			if got := x.d.RepairStats(); got != want || writes != 1+int(want.Attempts) || x.d.checked.unpersisted.Load() != 1-want.Saved {
				t.Fatalf("writes=%d stats=%+v want=%+v", writes, got, want)
			}
			if guard.active != 0 || guard.settlements != 1 || (guard.pending == 0) != (mode == "transient") {
				t.Fatal("physical permit leaked or settled incorrectly")
			}
			x.check(t, 0, payload, mode == "transient")
		})
	}
}

func TestReadCheckedRetryRevalidates(t *testing.T) {
	for _, mode := range []string{"proof", "generation", "quota", "guard", "coverage", "hole", "replacement", "cancel", "stop"} {
		t.Run(mode, func(t *testing.T) {
			freshRepairBudget(t)
			x := newCheckFixture(t, 512, true)
			tr := x.d.tailRangeFor(x.path)
			tr.setWindow(0, x.size, x.size)
			tr.add(0, x.size)
			if _, err := x.f.Write(make([]byte, 512)); err != nil {
				t.Fatal(err)
			}
			guard := testAllocationGuard(t, x.d.dir, 2<<20)
			x.d.allocation = guard
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			writes := 0
			x.d.checked.writeAt = func(f *os.File, b []byte, off int64) (int, error) {
				writes++
				if writes > 1 {
					return f.WriteAt(b, off)
				}
				switch mode {
				case "proof":
					if err := os.WriteFile(x.path+checksSuffix, []byte("changed"), 0600); err != nil {
						t.Error(err)
					}
				case "generation":
					x.d.removals.Add(1)
				case "quota":
					x.d.sharedQuota.Store(1)
				case "guard":
					guard.sample = nil
				case "coverage":
					tr.mu.Lock()
					tr.ranges = nil
					tr.mu.Unlock()
				case "hole":
					if err := f.Truncate(0); err != nil {
						t.Error(err)
					}
					if err := f.Truncate(x.size); err != nil {
						t.Error(err)
					}
				case "replacement":
					if err := os.Rename(x.path, x.path+".old"); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(x.path, make([]byte, 512), 0600); err != nil {
						t.Error(err)
					}
				case "cancel":
					cancel()
				case "stop":
					if err := guard.Close(); err != nil {
						t.Error(err)
					}
				}
				return 0, syscall.EIO
			}
			dst := []byte{0}
			n, _, err := x.d.ReadChecked(ctx, x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error { b[0] = 42; return nil })
			// A cancelled caller can return while the bounded worker finishes.
			x.d.tailMu.Lock()
			x.d.tailMu.Unlock()
			stats := x.d.RepairStats()
			want := RepairStats{Skipped: 1}
			switch mode {
			case "proof":
				want.Proof = 1
			case "quota", "guard", "stop":
				want.Capacity = 1
			case "cancel":
				want.Cancelled = 1
			case "hole":
				// Coarse file timestamps may defer detection to SEEK_HOLE.
				if stats.Unavailable == 1 {
					want.Unavailable = 1
				} else {
					want.Identity = 1
				}
			default:
				want.Identity = 1
			}
			if writes != 1 || stats != want || x.d.checked.unpersisted.Load() != 1 {
				t.Fatalf("unsafe retry: %d writes, %+v, want %+v", writes, stats, want)
			}
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) || stats.Cancelled != 1 || n != 0 || dst[0] != 0 {
					t.Fatal("cancellation lost")
				}
			case "replacement", "stop":
				if err == nil || n != 0 || dst[0] != 0 {
					t.Fatal("stale read succeeded")
				}
			default:
				if err != nil || n != 1 || dst[0] != 42 {
					t.Fatalf("lost verified bytes: %v", err)
				}
			}
			if raw, err := os.ReadFile(x.path); err != nil || !bytes.Equal(raw, make([]byte, 512)) {
				t.Fatal("changed media after invalidation")
			}
			if mode == "proof" {
				if raw, err := os.ReadFile(x.path + checksSuffix); err != nil || string(raw) != "changed" {
					t.Fatal("changed new proof")
				}
			} else if exists(x.path + checksSuffix) {
				t.Fatal("published proof")
			}
		})
	}
}

func TestReadCheckedBlockedRetryCancellation(t *testing.T) {
	freshRepairBudget(t)
	x := newCheckFixture(t, 512, false)
	if _, err := x.f.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	writes := 0
	x.d.checked.writeAt = func(f *os.File, b []byte, off int64) (int, error) {
		writes++
		if writes == 1 {
			return 0, syscall.EIO
		}
		close(entered)
		<-release
		return f.WriteAt(b, off)
	}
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
		t.Fatalf("no retry: %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("retry not reached")
	}
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || dst[0] != 0 {
		t.Error("cancelled read delivered bytes")
	}
	dst[0] = 7
	if repairRetries.try(time.Now().Add(time.Hour)) {
		repairRetries.finish(time.Now())
		t.Error("abandoned retry lost its slot")
	}
	close(release)
	x.d.tailMu.Lock()
	x.d.tailMu.Unlock()
	want := RepairStats{Attempts: 1, Failed: 1, Cancelled: 1}
	if got := x.d.RepairStats(); got != want || dst[0] != 7 || exists(x.path+checksSuffix) {
		t.Fatalf("late retry published or touched destination: %+v", got)
	}
}

func TestReadCheckedRepairRechecksAfterAdmission(t *testing.T) {
	x := newCheckFixture(t, 512, false)
	if _, err := x.f.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	guard := testAllocationGuard(t, x.d.dir, 2<<20)
	x.d.allocation = guard
	sample := guard.sample
	guard.sample = func() (allocationStats, error) {
		if err := os.WriteFile(x.path+checksSuffix, []byte("changed"), 0600); err != nil {
			t.Error(err)
		}
		return sample()
	}
	dst := []byte{0}
	n, _, err := x.d.ReadChecked(t.Context(), x.key, x.size, 0, dst, func(_ context.Context, _ int64, b []byte) error { b[0] = 42; return nil })
	if err != nil || n != 1 || dst[0] != 42 || x.d.RepairStats() != (RepairStats{Proof: 1}) {
		t.Fatalf("read failed or changed proof unnoticed: %v", err)
	}
	if raw, err := os.ReadFile(x.path); err != nil || !bytes.Equal(raw, make([]byte, 512)) {
		t.Fatal("wrote media after proof changed during admission")
	}
}
