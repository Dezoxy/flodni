package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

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
