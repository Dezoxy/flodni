package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestMixedReadPlan(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	matrixFixture(t, dir, 0, 1<<20)
	b := matrixFixture(t, dir, 1, 0)
	matrixFixture(t, dir, 2, 0)
	d := matrixFixture(t, dir, 3, 6<<20)
	// Materialize just the resume windows and D's two Matroska overlays.
	for _, file := range []struct {
		path       string
		id         byte
		off, count int64
	}{
		{b, 1, 80 << 20, capacityChunk},
		{d, 3, capacitySeek, 143 * capacityChunk},
	} {
		f, err := os.OpenFile(file.path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, err := f.Seek(file.off, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		src := rand.NewChaCha8([32]byte{capacitySeed + file.id})
		if _, err := io.CopyN(io.Discard, src, file.off); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(f, src, file.count); err != nil {
			t.Fatal(err)
		}
		if file.id == 3 {
			if _, err := f.WriteAt(mixedHeader(), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(mixedTail(), capacitySize-capacityChunk); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := capacityReport{Case: "mixed-cut", Viewers: make([]capacityViewer, 4)}
	readers, err := capacityReaders(root, dir, report)
	if err != nil {
		t.Fatal(err)
	}
	if readers[1].offset != 80<<20 {
		t.Fatalf("resume offset = %d", readers[1].offset)
	}
	readers[1].reads = readers[1].reads[:1]
	p := newCapacityPhases(report.Case, 1)
	close(p.start)
	if err := readers[1].read(t.Context(), root, dir, p); err != nil {
		t.Fatal(err)
	}
	readers[1].reads = readers[1].reads[:capacityReads]
	if err := report.mixedStarts(t.Context(), root, &readers[0]); err != nil {
		t.Fatal(err)
	}
	scan, err := readers[0].readPrefix(t.Context(), root, 8)
	if err != nil {
		t.Fatal(err)
	}
	if scan.start.IsZero() || scan.end.Before(scan.start) {
		t.Fatal("invalid scan window")
	}
	for i := range readers {
		readers[i].reads[0].end = scan.start.Add(-time.Millisecond)
		readers[i].reads[len(readers[i].reads)-1].end = scan.end.Add(time.Millisecond)
	}
	if err := report.recordScan(scan, readers); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["cold_ms"] == nil || fields["reopen_ms"] == nil || string(fields["scan_bytes"]) != "1048576" {
		t.Fatal("missing cold, reopen or scan measurement")
	}
	readers[2].reads[capacityReads-1].end = scan.end.Add(-time.Nanosecond)
	if report.recordScan(scan, readers) == nil {
		t.Fatal("accepted scan after viewer finished")
	}
	readers[0].expected[7][0] ^= 1
	if _, err := readers[0].readPrefix(t.Context(), root, 8); err == nil || err.Error() != "read 8: wrong bytes" {
		t.Fatalf("corrupt scan returned %v", err)
	}
	testMixedCut(t, root, &readers[3])
}

func testMixedCut(t *testing.T, root *os.Root, d *capacityReader) {
	t.Helper()
	for _, corrupt := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if corrupt {
				d.expected[capacityPrefix][0] ^= 1
			}
			p := newCapacityPhases("mixed-cut", 1)
			close(p.start)
			close(p.proceed)
			done := make(chan error, 1)
			go func() { done <- d.read(ctx, root, dir, p) }()
			if err := waitForFile(ctx, filepath.Join(dir, "viewer.seek")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.seeking:
				t.Fatal("tail read preceded source removal")
			case <-time.After(time.Second):
			}
			if err := writeAtomic(filepath.Join(dir, "source.held"), "1"); err != nil {
				t.Fatal(err)
			}
			err := <-done
			_, marker := os.Stat(filepath.Join(dir, "viewer.received"))
			if corrupt {
				if err == nil || err.Error() != "read 49: wrong bytes" || !errors.Is(marker, os.ErrNotExist) {
					t.Fatalf("bad tail result %v, marker %v", err, marker)
				}
			} else if err != nil || marker != nil || d.reads[capacityPrefix].start.Before(d.reads[capacityPrefix-1].end.Add(time.Second)) {
				t.Fatalf("tail read result %v, marker %v", err, marker)
			}
		})
	}
}
