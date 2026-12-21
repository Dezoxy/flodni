package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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
	if verifyCapacityRead(data, len(data)-1, nil, expected[0]) == nil || verifyCapacityRead(data, len(data), io.EOF, expected[0]) == nil {
		t.Fatal("accepted a short read or read error")
	}
	data[len(data)-1] ^= 1
	if verifyCapacityRead(data, len(data), nil, expected[0]) == nil {
		t.Fatal("accepted a corrupt final byte")
	}
}

func TestCapacityHoldProof(t *testing.T) {
	now := time.Now()
	hold := capacitySpan{now, now.Add(2 * time.Second)}
	seek := capacitySpan{now.Add(-time.Millisecond), hold.end.Add(time.Millisecond)}
	valid := [4]capacityViewer{{DuringHold: 3}, {DuringHold: 2}, {DuringHold: 9}, {}}
	for _, mode := range []string{"outage", "mixed-slow", "mixed-cut"} {
		if err := checkCapacityHold(mode, hold, seek, valid[:]); err != nil {
			t.Fatal(err)
		}
		if err := checkCapacityHold(mode, capacitySpan{now, hold.end.Add(-1)}, seek, valid[:]); err == nil {
			t.Errorf("%s accepted a short interruption", mode)
		}
		for i := range 3 {
			short := valid
			short[i].DuringHold = 1
			if checkCapacityHold(mode, hold, seek, short[:]) == nil {
				t.Errorf("%s missed insufficient progress for viewer %d", mode, i)
			}
		}
	}
	for _, mode := range []string{"baseline", "outage", "mixed-baseline", "mixed-slow", "mixed-cut"} {
		for _, bad := range []capacitySpan{{seek.start, now}, {seek.start, now.Add(time.Second)}, {now.Add(time.Second), seek.end}} {
			if checkCapacityHold(mode, hold, bad, valid[:]) == nil {
				t.Fatalf("%s accepted a cached, early or late seek", mode)
			}
		}
	}
	if err := checkCapacityHold("baseline", capacitySpan{now, now.Add(time.Microsecond)}, seek, nil); err != nil {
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
	reader := capacityReader{open: open, reads: reads, seek: true}
	m := reader.measure(3, capacitySpan{at(1101), at(4500)})
	if m.FirstMS != 600 || m.SeekMS != 700 || m.P95MS != 1 || m.P99MS != 500 || m.Stalls != 3 || m.MaxGapMS != 1699 || m.DuringHold != 2 || m.Bytes != capacityReads*capacityChunk {
		t.Fatalf("wrong latency or fully contained progress: %+v", m)
	}
	if want := float64(m.Bytes*8) / reads[len(reads)-1].end.Sub(open).Seconds() / 1e6; m.Mbps != want {
		t.Fatalf("mbps %v, want %v", m.Mbps, want)
	}
	reader.seek = false
	reader.reads = reads[:matrixReads]
	if steady := reader.measure(3, capacitySpan{}); steady.SeekMS != 0 || steady.P99MS != 700 || steady.DuringHold != 0 {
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
		if _, err := capacityPath(root, bad, nil); err == nil {
			t.Fatalf("accepted unsafe path %q", bad)
		}
	}
	info, err := capacityPath(root, file, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capacityPath(root, file, []os.FileInfo{info}); err == nil {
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
	for _, mode := range []string{"baseline", "outage", "mixed-baseline", "mixed-slow", "mixed-cut"} {
		t.Run(mode, func(t *testing.T) {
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
				hold, err := capacityHold(t.Context(), mode, dir, seekDone)
				if err != nil {
					t.Fatal(err)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				var want time.Duration
				if mode == "outage" || mode == "mixed-slow" || mode == "mixed-cut" {
					want = 2 * time.Second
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
				if _, err := capacityHold(ctx, "baseline", dir, seekDone); err == nil || ctx.Err() != nil {
					t.Fatalf("missing proof returned %v, outer context %v", err, ctx.Err())
				}
			})
		})
	}
}
