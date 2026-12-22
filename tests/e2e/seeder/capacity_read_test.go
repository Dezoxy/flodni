package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestCapacityChecksEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample")
	if err := writeRandom(path, capacitySeed, capacityChunk, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	expected := capacityDigests(0, 0, 1, false)
	if err := verifyCapacityRead(data, len(data), nil, expected[0]); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		n    int
		err  error
		want string
	}{
		{0, nil, "short read"},
		{0, io.EOF, "short read"},
		{0, &os.PathError{Err: io.ErrUnexpectedEOF}, "short read"},
		{0, &os.PathError{Err: syscall.EIO}, "read error"},
		{len(data) - 1, nil, "short read"},
		{len(data) - 1, syscall.EIO, "short read"},
		{len(data), io.EOF, "short read"},
		{len(data), syscall.EIO, "unexpected read status"},
	} {
		if got := verifyCapacityRead(data, tc.n, tc.err, expected[0]); got == nil || got.Error() != tc.want {
			t.Errorf("n=%d err=%v returned %v, want %s", tc.n, tc.err, got, tc.want)
		}
	}
	data[len(data)-1] ^= 1
	if got := verifyCapacityRead(data, len(data), nil, expected[0]); got == nil || got.Error() != "wrong bytes" {
		t.Fatalf("corrupt final byte returned %v", got)
	}
}

func TestCapacityTruncatedReadAt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample")
	// A corrupt prefix followed by EOF must stop the reader before the
	// first verified block can be reported to the other viewers.
	if err := writeRandom(path, capacitySeed+1, capacityChunk-1, nil); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat("sample")
	if err != nil {
		t.Fatal(err)
	}
	r := capacityReader{
		name: "sample", info: info,
		expected: capacityDigests(0, 0, 1, false), reads: make([]capacitySpan, 1),
	}
	phases := newCapacityPhases("matrix", 1)
	close(phases.start)
	close(phases.proceed)
	if got := r.read(t.Context(), root, dir, phases); got == nil || got.Error() != "read 1: short read" {
		t.Fatalf("truncated ReadAt returned %v", got)
	}
	if len(phases.prefixDone) != 0 {
		t.Fatal("short read signaled verified progress")
	}
}

func TestCapacityOverloadConcurrentFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		steady bool
		late   error
		want   string
	}{
		{"first read", false, errors.New("read 1: wrong bytes"), "viewer V02: read 1: wrong bytes"},
		{"steady", true, errors.New("read 2: short read"), "viewer V02: read 2: short read"},
		{"close", false, errors.New("close failed"), "viewer V02: close failed"},
		{"peer canceled", false, context.Canceled, "viewer V01: read 1: read error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				ctx, cancel := context.WithCancelCause(parent)
				defer cancel(nil)
				p := newCapacityPhases("matrix", 16)
				done := make(chan error, 16)
				inFlight := make(chan struct{})
				for id := range 16 {
					go func() {
						call := 1
						if tc.steady || id > 1 {
							if err := p.waitForPeers(ctx); err != nil {
								done <- err
								return
							}
							call++
						}
						switch id {
						case 0:
							<-inFlight
							err := verifyCapacityRead([]byte{0}, 0, syscall.EIO, [32]byte{})
							done <- fmt.Errorf("viewer V01: read %d: %w", call, err)
						case 1:
							// The outstanding call returns only after peer cancellation.
							close(inFlight)
							<-ctx.Done()
							time.Sleep(time.Second)
							done <- fmt.Errorf("viewer V02: %w", tc.late)
						default:
							<-ctx.Done()
							done <- ctx.Err()
						}
					}()
				}
				start := time.Now()
				err := waitOverload(parent, cancel, p, done, 16)
				if err == nil || err.Error() != tc.want || time.Since(start) != time.Second || len(done) != 0 {
					t.Fatalf("got %v after %v with %d pending completions", err, time.Since(start), len(done))
				}
			})
		})
	}
}

func TestCapacityOverloadCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		_, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		p := newCapacityPhases("matrix", 16)
		done := make(chan error, 16)
		done <- verifyCapacityRead([]byte{0}, 0, syscall.EIO, [32]byte{})
		for range 14 {
			done <- context.Canceled
		}
		// The last viewer never finishes closing. Only the time remaining
		// on the original deadline is available for cleanup.
		time.Sleep(4 * time.Second)
		start := time.Now()
		err := waitOverload(ctx, cancel, p, done, 16)
		if err == nil || err.Error() != "capacity reader timeout" || time.Since(start) != time.Second {
			t.Fatalf("incomplete cleanup returned %v after %v", err, time.Since(start))
		}
	})
}

func TestCapacityHoldProof(t *testing.T) {
	now := time.Now()
	hold := capacitySpan{now, now.Add(2 * time.Second)}
	seek := capacitySpan{now.Add(-time.Millisecond), hold.end.Add(time.Millisecond)}
	valid := [4]capacityViewer{{DuringHold: 3}, {DuringHold: 2}, {DuringHold: 9}, {}}
	if checkCapacityHold("mixed-cut", 4*time.Second, hold, seek, valid[:]) == nil {
		t.Fatal("accepted a two-second hold for a four-second cut")
	}
	for _, mode := range []string{"outage", "mixed-slow", "mixed-cut"} {
		if err := checkCapacityHold(mode, 2*time.Second, hold, seek, valid[:]); err != nil {
			t.Fatal(err)
		}
		if err := checkCapacityHold(mode, 2*time.Second, capacitySpan{now, hold.end.Add(-1)}, seek, valid[:]); err == nil {
			t.Errorf("%s accepted a short interruption", mode)
		}
		for i := range 3 {
			short := valid
			short[i].DuringHold = 1
			if checkCapacityHold(mode, 2*time.Second, hold, seek, short[:]) == nil {
				t.Errorf("%s missed insufficient progress for viewer %d", mode, i)
			}
		}
	}
	for _, mode := range []string{"baseline", "outage", "mixed-baseline", "mixed-slow", "mixed-cut"} {
		for _, bad := range []capacitySpan{{seek.start, now}, {seek.start, now.Add(time.Second)}, {now.Add(time.Second), seek.end}} {
			if checkCapacityHold(mode, 2*time.Second, hold, bad, valid[:]) == nil {
				t.Fatalf("%s accepted a cached, early or late seek", mode)
			}
		}
	}
	if err := checkCapacityHold("baseline", 2*time.Second, capacitySpan{now, now.Add(time.Microsecond)}, seek, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCapacityTiming(t *testing.T) {
	open := time.Now()
	at := func(ms int) time.Time { return open.Add(time.Duration(ms) * time.Millisecond) }
	reads := make([]capacitySpan, capacityReads)
	for i := range reads {
		reads[i] = capacitySpan{at(i*1000 + 100), at(i*1000 + 101)}
	}
	reads[0].end = at(600)
	reads[capacityPrefix].end = at(capacityPrefix*1000 + 800)
	reads[3].end = at(3600) // Exactly 500ms is not a stall.
	reads[4].end = at(4601)
	reader := capacityReader{label: "D", open: open, reads: reads, seek: true}
	m := reader.measure(capacitySpan{at(1101), at(4500)})
	if m.FirstMS != 600 || m.SeekMS != 700 || m.P95MS != 1 || m.P99MS != 500 || m.Stalls != 3 || m.MaxGapMS != 1699 || m.DuringHold != 2 || m.Bytes != capacityReads*capacityChunk {
		t.Fatalf("wrong latency or fully contained progress: %+v", m)
	}
	if want := float64(m.Bytes*8) / reads[len(reads)-1].end.Sub(open).Seconds() / 1e6; m.Mbps != want {
		t.Fatalf("mbps %v, want %v", m.Mbps, want)
	}
	reader.seek = false
	reader.reads = reads[:matrixReads]
	if steady := reader.measure(capacitySpan{}); steady.SeekMS != 0 || steady.P99MS != 700 || steady.DuringHold != 0 {
		t.Fatalf("matrix viewer D excluded an ordinary read: %+v", steady)
	}
}

func TestCapacityRejectsUnsafeFixtures(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file := filepath.Join(dir, "a")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{1}, capacitySize-1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"a", dir + "/../a", dir + "-other/a", filepath.Join(dir, "link")} {
		if _, err := capacityPath(root, bad, capacitySize, nil); err == nil {
			t.Fatalf("accepted unsafe path %q", bad)
		}
	}
	info, err := capacityPath(root, file, capacitySize, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capacityPath(root, file, capacitySize, []os.FileInfo{info}); err == nil {
		t.Fatal("accepted a duplicate file")
	}
}

func TestCapacityRejectsEarlySourceHold(t *testing.T) {
	dir := t.TempDir()
	if err := writeAtomic(filepath.Join(dir, "source.held"), "1"); err != nil {
		t.Fatal(err)
	}
	if err := beginCapacitySeek(dir); err == nil {
		t.Fatal("accepted a hold that preceded D's seek")
	}
	if _, err := os.Stat(filepath.Join(dir, "viewer.seek")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published a seek for an already held source")
	}
}

// Drive both sides of the actual file handshake with a virtual clock. The
// source sends nothing until it sees the reader's release in either case.
func TestCapacityHoldHandshake(t *testing.T) {
	for _, mode := range []string{"baseline", "outage", "mixed-baseline", "mixed-slow", "mixed-cut", "long-cut"} {
		t.Run(mode, func(t *testing.T) {
			clearCutEnv(t)
			var want time.Duration
			switch mode {
			case "outage", "mixed-slow", "mixed-cut":
				want = 2 * time.Second
			case "long-cut":
				want = 4 * time.Second
				mode = "mixed-cut"
				t.Setenv("CAPACITY_CUT_HOLD_MS", "4000")
				t.Setenv("CAPACITY_CUT_PLAYBACK", "confirmed")
			}
			cfg, err := cutConfig(mode)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				if err := beginCapacitySeek(dir); err != nil {
					t.Fatal(err)
				}
				source := newCapacityGate(t.Context(), dir)
				defer source.cancel(nil)
				seekDone := make(chan struct{})
				result := make(chan error, 1)
				go func() {
					result <- source.wait(true)
					close(seekDone)
				}()
				hold, err := capacityHold(t.Context(), mode, dir, seekDone, cfg.hold)
				if err != nil {
					t.Fatal(err)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				if got := hold.end.Sub(hold.start); got != want {
					t.Fatalf("hold %v, want %v", got, want)
				}
			})
		})
	}
}

func TestCapacityHoldRefusesIncompleteProof(t *testing.T) {
	for _, failure := range []string{"cached", "no hold", "premature resume", "no resume"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				seekDone := make(chan struct{})
				switch failure {
				case "cached":
					close(seekDone)
				case "premature resume", "no resume":
					if err := writeAtomic(filepath.Join(dir, "source.held"), "1"); err != nil {
						t.Fatal(err)
					}
					if failure == "premature resume" {
						if err := writeAtomic(filepath.Join(dir, "source.resumed"), "1"); err != nil {
							t.Fatal(err)
						}
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if _, err := capacityHold(ctx, "baseline", dir, seekDone, 2*time.Second); err == nil || ctx.Err() != nil {
					t.Fatalf("missing proof returned %v, outer context %v", err, ctx.Err())
				}
			})
		})
	}
}
