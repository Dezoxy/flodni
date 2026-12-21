package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Exercise the actual storage wrapper with a sparse file, including requests
// that start partway through the seek piece.
func capacityFixture(t *testing.T) (*capacityGate, func(int) error) {
	t.Helper()
	dir := t.TempDir()
	info := metainfo.Info{Name: "sample.mkv", PieceLength: pieceSize, Length: capacitySize}
	f, err := os.Create(filepath.Join(dir, info.Name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{1}, capacitySize-1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	base := storage.NewFileWithCompletion(dir, storage.NewMapPieceCompletion())
	t.Cleanup(func() { _ = base.Close() })
	g := newCapacityGate(t.Context(), dir)
	t.Cleanup(func() { g.cancel(nil) })
	s, err := (capacityStorage{base, g}).OpenTorrent(&info, metainfo.Hash{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return g, func(i int) error {
		_, err := s.Piece(info.Piece(i)).ReadAt(make([]byte, 1), 100)
		return err
	}
}

func capacityMark(t *testing.T, g *capacityGate, name string) {
	t.Helper()
	if err := writeAtomic(filepath.Join(g.out, name), "1"); err != nil {
		t.Fatal(err)
	}
}

const seekPiece = capacitySeek / pieceSize

func TestCapacitySourceHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, read := capacityFixture(t)
		if err := read(seekPiece); err != nil { // seed verification
			t.Fatal(err)
		}
		g.armed.Store(true)
		if err := read(seekPiece - 1); err != nil {
			t.Fatal(err)
		}
		capacityMark(t, g, "viewer.seek")
		done := make(chan error, 3)
		go func() { done <- read(seekPiece) }()
		synctest.Wait()
		if _, err := os.Stat(filepath.Join(g.out, "source.held")); err != nil {
			t.Fatal(err)
		}
		go func() { done <- read(seekPiece) }()
		go func() { done <- read(seekPiece + 1) }()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("D delivered data during the hold")
		}
		capacityMark(t, g, "viewer.release")
		for range 3 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(filepath.Join(g.out, "source.resumed")); err != nil {
			t.Fatal(err)
		}
		if err := read(seekPiece); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCapacitySourceRefusesPrematureDemand(t *testing.T) {
	g, read := capacityFixture(t)
	g.armed.Store(true)
	if err := read(seekPiece); err == nil || g.ctx.Err() == nil {
		t.Fatal("premature seek was accepted")
	}
	if _, err := os.Stat(filepath.Join(g.out, "source.held")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published a hold without a seek")
	}
}

func TestCapacitySourceAbort(t *testing.T) {
	for _, name := range []string{"watchdog", "cancel"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, read := capacityFixture(t)
				g.armed.Store(true)
				capacityMark(t, g, "viewer.seek")
				done := make(chan error, 2)
				for range 2 {
					go func() { done <- read(seekPiece) }()
				}
				synctest.Wait()
				start := time.Now()
				if name == "cancel" {
					g.cancel(context.Canceled)
				}
				for range 2 {
					if err := <-done; err == nil {
						t.Fatal("failed hold delivered bytes")
					}
				}
				if name == "watchdog" && (time.Since(start) != 12*time.Second || !errors.Is(context.Cause(g.ctx), context.DeadlineExceeded)) {
					t.Fatal("missing or late source watchdog")
				}
				if _, err := os.Stat(filepath.Join(g.out, "source.resumed")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("failed hold signalled recovery")
				}
			})
		})
	}
}

func TestCapacitySourceConfig(t *testing.T) {
	t.Setenv("CAPACITY_SOAK", "") // Restore the inherited value at cleanup.
	if err := os.Unsetenv("CAPACITY_SOAK"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, viewers, layout string
		files                 int
		matrix                bool
	}{
		{"", "", "", 4, false},
		{"baseline", "", "", 4, false},
		{"outage", "", "", 4, false},
		{"matrix", "1", "separate", 1, true},
		{"matrix", "2", "separate", 2, true},
		{"matrix", "4", "separate", 4, true},
		{"matrix", "8", "separate", 8, true},
		{"matrix", "8", "shared", 1, true},
		{"matrix", "16", "separate", 16, true},
		{"matrix", "16", "shared", 1, true},
		{"matrix", "32", "separate", 32, true},
		{"matrix", "32", "shared", 1, true},
	} {
		t.Run(tc.mode+tc.viewers+tc.layout, func(t *testing.T) {
			t.Setenv("CAPACITY_CASE", tc.mode)
			setMatrix(t, tc.viewers, tc.layout, "25")
			cfg, err := capacitySourceConfig()
			if err != nil || cfg.files != tc.files || (cfg.mode == "matrix") != tc.matrix || cfg.lifetime != 3*time.Minute {
				t.Fatalf("got %+v, error %v", cfg, err)
			}
			if tc.matrix && strconv.Itoa(cfg.viewers) != tc.viewers {
				t.Fatalf("lost viewer count for fixture names and sizes: %+v", cfg)
			}
		})
	}
	t.Setenv("CAPACITY_CASE", "matrix")
	setMatrix(t, "64", "separate", "25")
	if _, err := capacitySourceConfig(); err == nil {
		t.Fatal("accepted oversized matrix")
	}
}

func TestCapacitySourceSoak(t *testing.T) {
	for _, tc := range []struct {
		mode, viewers, layout, mbps, flag string
		valid                             bool
	}{
		{"matrix", "4", "separate", "25", "1", true},
		{"matrix", "4", "shared", "25", "1", false},
		{"matrix", "4", "separate", "80", "1", false},
		{"matrix", "16", "separate", "25", "1", false},
		{"baseline", "4", "separate", "25", "1", false},
		{"mixed-cut", "4", "separate", "25", "1", false},
		{"matrix", "4", "separate", "25", "0", false},
		{"matrix", "4", "separate", "25", "", false},
		{"matrix", "4", "separate", "25", "true", false},
	} {
		t.Setenv("CAPACITY_CASE", tc.mode)
		setMatrix(t, tc.viewers, tc.layout, tc.mbps)
		t.Setenv("CAPACITY_SOAK", tc.flag)
		cfg, err := capacitySourceConfig()
		if (err == nil) != tc.valid || tc.valid && cfg.lifetime != 6*time.Hour+30*time.Minute {
			t.Errorf("%+v returned %+v, %v", tc, cfg, err)
		}
	}
}

func TestCapacitySourcePayload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var counters torrent.ConnStats
		counters.BytesWritten.Add(500)
		counters.BytesReadData.Add(100)
		done := make(chan error, 1)
		go func() { done <- serveCapacitySource(ctx, out, true, counters.Copy) }()
		synctest.Wait()
		check := func(name, want string) {
			t.Helper()
			got, err := os.ReadFile(filepath.Join(out, name))
			if err != nil || string(got) != want {
				t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
			}
		}
		check("source.ready", "1")
		check("source.bytes", "0")
		counters.BytesWrittenData.Add(456)
		time.Sleep(249 * time.Millisecond)
		synctest.Wait()
		check("source.bytes", "0")
		time.Sleep(time.Millisecond)
		synctest.Wait()
		check("source.bytes", "456")
		counters.BytesWrittenData.Add(1 << 32)
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		check("source.bytes", "4294967752")
		counter := filepath.Join(out, "source.bytes")
		before, err := os.Stat(counter)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if after, err := os.Stat(counter); err != nil || !os.SameFile(before, after) {
			t.Fatal("rewrote unchanged payload")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("source cancellation: %v", err)
		}
	})
}

func TestCapacitySourcePayloadRegression(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var counters torrent.ConnStats
		counters.BytesWrittenData.Add(2)
		done := make(chan error, 1)
		go func() { done <- serveCapacitySource(ctx, out, true, counters.Copy) }()
		synctest.Wait()
		counters.BytesWrittenData.Add(-1)
		if err := <-done; err == nil || ctx.Err() != nil {
			t.Fatalf("expected a counter regression error, got %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(out, "source.bytes")); err != nil || string(got) != "2" {
			t.Fatal("lost the last valid payload")
		}
	})
}

func TestCapacitySourcePayloadWriteFailure(t *testing.T) {
	for _, phase := range []string{"initial", "sample"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				out := t.TempDir()
				failWrite := func() {
					if err := os.Mkdir(filepath.Join(out, "source.bytes.tmp"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "initial" {
					failWrite()
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				done := make(chan error, 1)
				var counters torrent.ConnStats
				go func() { done <- serveCapacitySource(ctx, out, true, counters.Copy) }()
				synctest.Wait()
				if phase == "sample" {
					failWrite()
					counters.BytesWrittenData.Add(1)
				} else if _, err := os.Stat(filepath.Join(out, "source.ready")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("announced readiness without a counter")
				}
				if err := <-done; err == nil || ctx.Err() != nil {
					t.Fatalf("expected a counter write error, got %v", err)
				}
			})
		})
	}
}

func TestCapacitySourcePairSkipsPayload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := serveCapacitySource(ctx, out, false, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("source deadline: %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, "source.ready")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(out, "source.bytes")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("paired source published matrix evidence")
		}
	})
}

func TestCapacitySourcePayloadBeforeReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := t.TempDir()
		var counters torrent.ConnStats
		counters.BytesWrittenData.Add(8192)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if err := serveCapacitySource(ctx, out, true, counters.Copy); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("source deadline: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(out, "source.bytes"))
		if err != nil || string(got) != "8192" {
			t.Fatalf("payload before first tick = %q, %v, want 8192", got, err)
		}
	})
}
