package torrstor

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

func budgetCache(t *testing.T, size int64) *Cache {
	t.Helper()
	c := NewCache(4*size, nil)
	c.Init(&metainfo.Info{PieceLength: size, Length: 3*size + 3, Pieces: make([]byte, 80)}, metainfo.Hash{byte(size)})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func checkPieceBudget(t *testing.T, limit, wantRetained, wantTrimmed int64) {
	t.Helper()
	retained, trimmed := SamplePieceBudget(limit)
	if retained != wantRetained || trimmed != wantTrimmed {
		t.Fatalf("limit %d got retained %d trimmed %d, want %d and %d", limit, retained, trimmed, wantRetained, wantTrimmed)
	}
	if limit > 0 {
		m := CacheMemory()
		if retained != m.CompleteCapacity+m.PartialCapacity+m.FreeBytes {
			t.Fatalf("retained %d disagrees with scrape %+v", retained, m)
		}
	}
}

func TestPieceBudgetAcrossCaches(t *testing.T) {
	a, b := budgetCache(t, 32), budgetCache(t, 64)
	partial, tail := a.pieces[0], a.pieces[3]
	for _, p := range []*Piece{partial, tail} {
		if n, err := p.WriteAt([]byte("abc"), 0); err != nil || n != 3 {
			t.Fatalf("write %d bytes: %v", n, err)
		}
	}
	if err := tail.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		fetch(t, b, i, 1, time.Now().Unix())
	}
	for i := range 3 {
		b.pieces[i].Release() // two spares fit, one goes to the collector
	}
	checkPieceBudget(t, 0, 0, 0)
	checkPieceBudget(t, -1, 0, 0)
	checkPieceBudget(t, 193, 192, 0)
	fetch(t, b, 0, 1, time.Now().Unix()) // reuse, then overlap
	fetch(t, b, 0, 1, time.Now().Unix())
	checkPieceBudget(t, 193, 192, 0)
	b.pieces[0].Release()
	checkPieceBudget(t, 192, 64, 128) // neither cache reaches the limit alone
	checkPieceBudget(t, 1, 64, 0)
	if m := CacheMemory(); m.FreeBytes != 0 || m.CompleteBytes != 3 || m.PartialBytes != 3 {
		t.Fatalf("unexpected payload after trim: %+v", m)
	}
	for _, p := range []*Piece{partial, tail} {
		got := make([]byte, 3)
		if n, err := p.ReadAt(got, 0); err != nil || n != len(got) || !bytes.Equal(got, []byte("abc")) {
			t.Fatal("trim changed downloaded bytes")
		}
	}
	dst := make([]byte, 3)
	if partial.copyCompletedBytes(0, dst) || !tail.copyCompletedBytes(0, dst) || string(dst) != "abc" {
		t.Fatal("trim changed verified residency")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if a.inUseBytes.Load() != 0 {
		t.Fatal("drop left piece capacity attributed to a closed cache")
	}
	checkPieceBudget(t, 1, 0, 0)
}

func TestPieceBudgetDoesNotWaitForPiecesOrReaders(t *testing.T) {
	c := budgetCache(t, 32)
	fetch(t, c, 0, 1, time.Now().Unix())
	fetch(t, c, 1, 1, time.Now().Unix())
	c.pieces[1].Release()
	c.muReaders.Lock()
	defer c.muReaders.Unlock()
	p := c.pieces[0].mPiece
	p.mu.Lock()
	defer p.mu.Unlock()
	done := make(chan [2]int64, 1)
	go func() {
		retained, trimmed := SamplePieceBudget(1)
		done <- [2]int64{retained, trimmed}
	}()
	select {
	case got := <-done:
		if got != [2]int64{32, 32} {
			t.Fatalf("unexpected sample %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sampling waited for a reader or piece lock")
	}
}

func TestPieceBudgetConcurrentReleaseAndClose(t *testing.T) {
	c := budgetCache(t, 64)
	p := c.pieces[0]
	start := make(chan struct{})
	var wg, halfway sync.WaitGroup
	halfway.Add(4)
	for range 2 {
		wg.Go(func() {
			<-start
			for i := range 500 {
				if i == 250 {
					halfway.Done()
				}
				if n, err := p.WriteAt([]byte{7}, 0); err != nil || n != 1 {
					t.Errorf("write %d bytes: %v", n, err)
				}
				p.Release()
			}
		})
		wg.Go(func() {
			<-start
			for i := range 500 {
				if i == 250 {
					halfway.Done()
				}
				retained, trimmed := SamplePieceBudget(1)
				if retained < 0 || trimmed < 0 || trimmed > 64 || c.freeBytes.Load() < 0 {
					t.Errorf("invalid concurrent sample %d/%d", retained, trimmed)
				}
			}
		})
	}
	close(start)
	halfway.Wait()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	wg.Wait()
	if c.inUseBytes.Load() != 0 || c.freeBytes.Load() != 0 || c.free != nil {
		t.Fatal("closed cache retained spare buffers")
	}
	checkPieceBudget(t, 1, 0, 0)
}
