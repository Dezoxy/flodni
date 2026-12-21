package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func setMatrix(t *testing.T, viewers, layout, mbps string) {
	t.Helper()
	t.Setenv("CAPACITY_POLL", "") // Restore the inherited value at cleanup.
	if err := os.Unsetenv("CAPACITY_POLL"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAPACITY_VIEWERS", viewers)
	t.Setenv("CAPACITY_LAYOUT", layout)
	t.Setenv("CAPACITY_MBPS", mbps)
}

func TestMatrixIsolatesPolling(t *testing.T) {
	t.Setenv("CAPACITY_POLL", "1")
	t.Run("ordinary readers", func(t *testing.T) {
		setMatrix(t, "4", "separate", "25")
		if _, set := os.LookupEnv("CAPACITY_POLL"); set {
			t.Fatal("ordinary matrix reader inherited polling")
		}
	})
	if os.Getenv("CAPACITY_POLL") != "1" {
		t.Fatal("inherited polling flag was not restored")
	}
}

func TestMatrixConfig(t *testing.T) {
	for _, viewers := range []int{1, 2, 4, 8, 16, 32} {
		for _, layout := range []string{"shared", "separate"} {
			for _, mbps := range []int{8, 25, 80} {
				setMatrix(t, strconv.Itoa(viewers), layout, strconv.Itoa(mbps))
				v, l, m, err := matrixConfig()
				if viewers == 1 && layout == "shared" {
					if err == nil {
						t.Fatal("accepted a single shared viewer")
					}
				} else if err != nil || v != viewers || l != layout || m != mbps {
					t.Fatalf("%d %s %d returned %d %q %d, %v", viewers, layout, mbps, v, l, m, err)
				}
			}
		}
	}
	for key, bad := range map[string][]string{
		"CAPACITY_VIEWERS": {"", "0", "3", "9", "15", "17", "31", "33", "64", "04", "+2", "8 ", "016", "+32"},
		"CAPACITY_LAYOUT":  {"", "Shared", " separate", "other"},
		"CAPACITY_MBPS":    {"", "0", "24", "81", "08", "+25", "80\n"},
	} {
		for _, value := range bad {
			setMatrix(t, "2", "shared", "25")
			t.Setenv(key, value)
			if _, _, _, err := matrixConfig(); err == nil || err.Error() != "invalid "+key {
				t.Fatalf("%s=%q returned %v", key, value, err)
			}
		}
	}
}

func TestMatrixLabelsAndSizes(t *testing.T) {
	for _, tc := range []struct {
		viewers     int
		first, last string
		size        int64
	}{
		{1, "A", "A", 256<<20 + 12345},
		{8, "A", "H", 256<<20 + 12345},
		{16, "V01", "V16", 32<<20 + 12345},
		{32, "V01", "V32", 32<<20 + 12345},
	} {
		if matrixLabel(0, tc.viewers) != tc.first || matrixLabel(tc.viewers-1, tc.viewers) != tc.last || matrixFileSize(tc.viewers) != tc.size {
			t.Errorf("unexpected labels or fixture size for %d viewers", tc.viewers)
		}
	}
}

// Only materialize the prefix that the readers can reach. The rest of the
// fixture is sparse, with the same stat size as a real source.
func matrixFixture(t *testing.T, dir string, id int, size int64) string {
	t.Helper()
	return matrixViewerFixture(t, dir, id, 8, size)
}

func matrixViewerFixture(t *testing.T, dir string, id, viewers int, size int64) string {
	t.Helper()
	marker, length := fmt.Sprintf("%c.path", 'a'+id), int64(capacitySize)
	if viewers > 8 {
		marker, length = fmt.Sprintf("v%02d.path", id+1), 32<<20+12345
	}
	path := filepath.Join(dir, fmt.Sprintf("fixture-%d", id))
	if err := writeRandom(path, byte(capacitySeed+id), size, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, length); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(filepath.Join(dir, marker), path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMatrixReads(t *testing.T) {
	for _, tc := range []struct {
		viewers int
		layout  string
		mbps    int
	}{
		{1, "separate", 8},
		{4, "separate", 25},
		{8, "shared", 80},
		{16, "separate", 25},
		{32, "shared", 80},
	} {
		t.Run(fmt.Sprintf("%d-%s-%d", tc.viewers, tc.layout, tc.mbps), func(t *testing.T) {
			setMatrix(t, strconv.Itoa(tc.viewers), tc.layout, strconv.Itoa(tc.mbps))
			dir := t.TempDir()
			if tc.layout == "shared" {
				stagger := int64(2 << 20)
				if tc.viewers > 8 {
					stagger = 512 << 10
				}
				matrixViewerFixture(t, dir, 0, tc.viewers, int64(tc.viewers-1)*stagger+(12<<20))
			} else {
				for id := range tc.viewers {
					matrixViewerFixture(t, dir, id, tc.viewers, 12<<20)
				}
			}
			if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				start := time.Now()
				report, err := readCapacity(ctx, "matrix", dir, dir)
				if err != nil {
					t.Fatal(err)
				}
				interval := 128 * 1024 * 8 * time.Second / time.Duration(tc.mbps*1e6)
				if elapsed := time.Since(start); elapsed != 95*interval {
					t.Fatalf("concurrent read duration %v, want %v", elapsed, 95*interval)
				}
				data, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				if len(fields) != 4 || string(fields["case"]) != `"matrix"` || string(fields["layout"]) != strconv.Quote(tc.layout) || string(fields["mbps"]) != strconv.Itoa(tc.mbps) || len(report.Viewers) != tc.viewers {
					t.Fatalf("unexpected report %s", data)
				}
				for id, row := range report.Viewers {
					want := string(rune('A' + id))
					if tc.viewers > 8 {
						want = fmt.Sprintf("V%02d", id+1)
					}
					if row.ID != want || row.Bytes != 12<<20 || row.SeekMS != 0 || row.DuringHold != 0 || row.MaxGapMS != milliseconds(interval) || row.P99MS != 0 {
						t.Fatalf("viewer %d: %+v", id, row)
					}
				}
			})
			if _, err := os.Stat(filepath.Join(dir, "viewer.seek")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unexpected seek marker")
			}
		})
	}
}

func TestMatrixRejectsCorruptSharedTailAndDuplicateSeparateFile(t *testing.T) {
	dir := t.TempDir()
	if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
		t.Fatal(err)
	}
	// B's final read at the end of its 2–14 MiB window lies beyond A's 0–12 MiB.
	path := matrixFixture(t, dir, 0, 14<<20-1)
	setMatrix(t, "2", "shared", "25")
	synctest.Test(t, func(t *testing.T) {
		_, err := readCapacity(t.Context(), "matrix", dir, dir)
		if err == nil || err.Error() != "viewer B: read 96: wrong bytes" {
			t.Fatalf("invalid shared tail returned %v", err)
		}
	})
	if err := writeAtomic(filepath.Join(dir, "b.path"), path); err != nil {
		t.Fatal(err)
	}
	setMatrix(t, "2", "separate", "25")
	if _, err := readCapacity(t.Context(), "matrix", dir, dir); err == nil || err.Error() != "viewer B: duplicate fixture" {
		t.Fatalf("duplicate fixture returned %v", err)
	}
}

func TestMatrixLargeFixtures(t *testing.T) {
	dir := t.TempDir()
	if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
		t.Fatal(err)
	}
	// Only V32 reaches the final chunk of the 27.5 MiB shared window.
	path := matrixViewerFixture(t, dir, 0, 32, 31*(512<<10)+(12<<20)-capacityChunk)
	setMatrix(t, "32", "shared", "80")
	synctest.Test(t, func(t *testing.T) {
		_, err := readCapacity(t.Context(), "matrix", dir, dir)
		if err == nil || err.Error() != "viewer V32: read 96: wrong bytes" {
			t.Fatalf("invalid shared tail returned %v", err)
		}
	})
	setMatrix(t, "16", "separate", "8")
	if err := writeAtomic(filepath.Join(dir, "v02.path"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := readCapacity(t.Context(), "matrix", dir, dir); err == nil || err.Error() != "viewer V02: duplicate fixture" {
		t.Fatalf("duplicate fixture returned %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	other := matrixViewerFixture(t, dir, 1, 16, 0)
	checkOpen := func(name string) {
		t.Helper()
		r := capacityReader{name: filepath.Base(name), info: info}
		if err := r.read(t.Context(), root, dir, capacityPhases{}); err == nil || err.Error() != "fixture changed at open" {
			t.Fatalf("changed fixture returned %v", err)
		}
	}
	checkOpen(other)
	if err := os.Truncate(path, capacitySize); err != nil {
		t.Fatal(err)
	}
	checkOpen(path)
	if _, err := readCapacity(t.Context(), "matrix", dir, dir); err == nil || err.Error() != "viewer V01: invalid fixture or size" {
		t.Fatalf("legacy fixture size returned %v", err)
	}
}

func TestMatrixCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
		t.Fatal(err)
	}
	setMatrix(t, "2", "shared", "8")
	// B starts in a sparse region. A has valid data and would stay active
	// for several intervals if the other viewer's failure did not cancel it.
	matrixFixture(t, dir, 0, 2<<20)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := readCapacity(t.Context(), "matrix", dir, dir)
		if err == nil || err.Error() != "viewer B: read 1: wrong bytes" {
			t.Fatalf("unexpected failure: %v", err)
		}
		synctest.Wait()
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("waited %v after first read failure", elapsed)
		}
	})
	t.Setenv("CAPACITY_CASE", "matrix")
	t.Setenv("CAPACITY_MBPS", "bad")
	synctest.Test(t, func(t *testing.T) {
		if err := runCapacityRead(dir); err == nil || err.Error() != "invalid CAPACITY_MBPS" {
			t.Fatalf("reader did not reject invalid matrix config: %v", err)
		}
	})
}

func TestMatrixFirstReadBarrier(t *testing.T) {
	dir := t.TempDir()
	path := matrixFixture(t, dir, 0, 3*capacityChunk)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	info, err := capacityPath(root, path, capacitySize, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, abort := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := capacityReader{
				name: filepath.Base(path), info: info, interval: 100 * time.Millisecond,
				expected: capacityDigests(0, 0, 3, false), reads: make([]capacitySpan, 3),
			}
			phases := newCapacityPhases("matrix", 2)
			close(phases.start)
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- r.read(ctx, root, dir, phases) }()
			select {
			case <-phases.prefixDone:
			case err := <-done:
				t.Fatalf("reader returned before the first-read barrier: %v", err)
			}
			if time.Since(start) != 0 {
				t.Fatal("reader paced before reporting its first verified read")
			}
			// A second viewer's cold open takes several read intervals.
			time.Sleep(time.Second)
			if abort {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled barrier returned %v", err)
				}
				return
			}
			close(phases.proceed)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			m := r.measure(capacitySpan{})
			if m.FirstMS != 0 || m.P99MS != 0 || m.MaxGapMS != 1000 || time.Since(start) != time.Second+r.interval {
				t.Fatalf("barrier changed latency or pacing: %+v", m)
			}
			if want := float64(m.Bytes*8) / 1.1 / 1e6; m.Mbps != want {
				t.Fatalf("mbps %v excludes barrier, want %v", m.Mbps, want)
			}
		})
	}
}

func TestMatrixOverlap(t *testing.T) {
	now := time.Now()
	reader := func(start int) capacityReader {
		reads := make([]capacitySpan, 5)
		for i := range reads {
			at := now.Add(time.Duration(start+i*2) * time.Second)
			reads[i] = capacitySpan{at, at.Add(time.Second)}
		}
		return capacityReader{reads: reads}
	}
	for _, tc := range []struct {
		name  string
		delay int
		ok    bool
	}{
		{"same start", 0, true},
		{"two full calls including endpoints", 4, true},
		{"partial calls do not count", 5, false},
		{"middle viewer finishes first", -5, false},
		{"serial", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkMatrixOverlap([]capacityReader{reader(0), reader(tc.delay), reader(0)})
			if (err == nil) != tc.ok || (err != nil && err.Error() != "insufficient matrix overlap") {
				t.Fatalf("overlap returned %v", err)
			}
		})
	}
	group := make([]capacityReader, 32)
	for id := range group {
		group[id] = reader(0)
	}
	if err := checkMatrixOverlap(group); err != nil {
		t.Fatal(err)
	}
	group[31] = reader(10)
	if err := checkMatrixOverlap(group); err == nil || err.Error() != "insufficient matrix overlap" {
		t.Fatalf("serial V32 returned %v", err)
	}
	// All viewers start together, but only the middle viewer falls behind.
	// Its second steady read straddles the other viewers' final completion.
	slow := reader(0)
	for i := 2; i < len(slow.reads); i++ {
		slow.reads[i].end = slow.reads[i].end.Add(6 * time.Second)
		if i > 2 {
			slow.reads[i].start = slow.reads[i].start.Add(6 * time.Second)
		}
	}
	if err := checkMatrixOverlap([]capacityReader{reader(0), slow, reader(0)}); err == nil {
		t.Fatal("accepted a viewer with only one full steady call in the common window")
	}
}
