package torrstor

import (
	"sync/atomic"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

func TestEvictionShortTail(t *testing.T) {
	// Two full pieces and a short final piece, oldest first. No reader of
	// this file is active, so its tail is eligible.
	for _, tc := range []struct {
		name                                    string
		capacity, wantSize, wantTail, wantCount int64
	}{
		{"at capacity", 36, 36, 4, 0},
		{"tail enough", 32, 32, 0, 1},
		{"tail insufficient", 31, 16, 0, 2},
		{"exact whole despite older tail", 20, 20, 4, 1},
		{"tail and whole", 16, 16, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cache{
				capacity: tc.capacity, pieceLength: 16, pieceCount: 3, totalLength: 36,
				pieces: make(map[int]*Piece), readers: make(map[*Reader]struct{}),
				pieceInRange: make([]bool, 3), freeCap: 3,
			}
			for id, size := range []int{16, 16, 4} {
				c.pieces[id] = NewPiece(id, c)
				fetch(t, c, id, size, int64((id+1)%3))
				c.pieces[id].Complete.Store(true)
			}
			before := EvictionCounts()
			c.evictNow()
			if got := stored(c); got != tc.wantSize {
				t.Errorf("active bytes = %d, want %d", got, tc.wantSize)
			}
			if got := atomic.LoadInt64(&c.pieces[2].Size); got != tc.wantTail {
				t.Errorf("tail bytes = %d, want %d", got, tc.wantTail)
			}
			if got := evictionDelta(before)[zoneNoReader][0]; got != tc.wantCount {
				t.Errorf("evicted %d pieces, want %d", got, tc.wantCount)
			}
		})
	}
}

// A reader pins piece 20 of the first file. The second file ends in a
// quarter piece outside the reader's protected range. The first candidate
// disappears after the scan and may already have a partial refetch.
func TestEvictionStaleCandidate(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name                 string
		refetch              int
		wantBytes, wantCount int64
	}{
		{"released", 0, 6 * mib, 1},
		{"partial refetch", mib / 2, 5*mib + mib/2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tor, c := newMetricsTestCacheFor(t, metainfo.Info{
				Name: "test", PieceLength: mib, Pieces: make([]byte, 20*42),
				Files: []metainfo.FileInfo{
					{Length: 40 * mib, Path: []string{"first"}},
					{Length: mib + mib/4, Path: []string{"second"}},
				},
			})
			r := keepReader(c, tor, 20, 1)
			t.Cleanup(func() { c.CloseReader(r) })
			c.muRemove.Lock()
			defer c.muRemove.Unlock()
			complete(t, c, 20, 0)
			complete(t, c, 27, 1)
			fetch(t, c, 41, mib/4, 2)
			c.pieces[41].Complete.Store(true)
			for id := 28; id <= 32; id++ {
				complete(t, c, id, int64(id))
			}
			candidates, view, _ := c.scanEvictable()
			if len(candidates) != 7 || candidates[0].Id != 27 || candidates[1].Id != 41 {
				t.Fatalf("unexpected candidates %v", ids(candidates))
			}
			c.pieces[27].Release()
			if tc.refetch > 0 {
				fetch(t, c, 27, tc.refetch, 100)
			}
			before := EvictionCounts()
			c.evictCandidates(candidates, view)
			if got := stored(c); got != tc.wantBytes {
				t.Errorf("active bytes = %d, want %d", got, tc.wantBytes)
			}
			if !c.pieces[20].Complete.Load() || atomic.LoadInt64(&c.pieces[27].Size) != int64(tc.refetch) {
				t.Error("evicted reader's piece or partial refetch")
			}
			if got := evictionDelta(before)[zoneAheadUnread][1]; got != tc.wantCount {
				t.Errorf("evicted %d pieces, want %d", got, tc.wantCount)
			}
		})
	}
}

func TestEvictionExhaustsEligiblePieces(t *testing.T) {
	tor, c := newMetricsTestCache(t)
	r := keepReader(c, tor, 20, 1)
	t.Cleanup(func() { c.CloseReader(r) })
	// The file head and the current reader's piece are protected.
	for _, id := range []int{0, 1, 2, 3, 4, 5, 20, 10} {
		complete(t, c, id, int64(id))
	}
	c.evictNow()
	c.evictNow() // no eligible pieces remain
	if c.pieces[10].Complete.Load() || !c.pieces[20].Complete.Load() || stored(c) != 7<<20 {
		t.Errorf("want only piece 10 evicted, stored %d", stored(c))
	}
}

// Releasing a later candidate after the scan brings the cache to capacity.
// The still-valid first candidate must survive without an eviction event.
func TestEvictionLaterCandidateAlreadyReleased(t *testing.T) {
	_, c := newMetricsTestCache(t)
	c.muRemove.Lock()
	defer c.muRemove.Unlock()
	for id := 10; id <= 16; id++ {
		complete(t, c, id, int64(id))
	}
	candidates, view, filled := c.scanEvictable()
	if len(candidates) != 7 || filled != c.capacity+c.pieceLength {
		t.Fatalf("unexpected scan: %d bytes, candidates %v", filled, ids(candidates))
	}
	candidates[1].Release()
	before := EvictionCounts()
	c.evictCandidates(candidates, view)
	if got := stored(c); got != c.capacity || !candidates[0].Complete.Load() {
		t.Errorf("want first candidate retained at capacity, stored %d of %d", got, c.capacity)
	}
	if got := evictionDelta(before)[zoneNoReader][0]; got != 0 {
		t.Errorf("extra evictions = %d, want 0", got)
	}
}
