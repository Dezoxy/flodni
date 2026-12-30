package readahead

import (
	"bytes"
	"math"
	"testing"
)

// A is halfway through a chunk late in its file. B has one playable
// chunk and keeps adding to an island beyond a gap. Each admission
// fills the same budget again, leaving the fresh chunk ineligible.
func TestEvictAheadKeepsPlayerRunsUnderPressure(t *testing.T) {
	const first = 100
	const player = first*testBase + testBase/2
	for _, tc := range []struct {
		name        string
		chunksA     int64
		islandStart int64
		wantNear    int64
	}{
		// A holds more, but only B has a chunk at the share boundary.
		{"outside share before larger path", 4, 3, 0},
		// Equal holdings, both inside a 2.5 chunk share. B's island
		// starts 2 chunks ahead, A's last chunk only 1.5 ahead.
		{"distance from each player breaks ties", 3, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pl players
			pl.set("A", player)
			pl.set("B", 0)
			budget := (tc.chunksA + 2) * testBase
			c := newPlayerCache(budget, syncRun, pl.get)
			for i := range tc.chunksA {
				putChunk(c, "A", first+i)
			}
			putChunk(c, "B", 0)
			putChunk(c, "B", tc.islandStart)

			const limit = 200 * testBase
			wantA := tc.chunksA*testBase - testBase/2
			for n := int64(1); n <= 8; n++ {
				fresh := tc.islandStart + n
				putChunk(c, "B", fresh)
				a, b := c.CoveredRun("A", player, limit), c.CoveredRun("B", 0, limit)
				byReason, near := c.EvictionsByReason(), c.NearPlayerEvictions()
				used, _, entries := c.Stats()
				if n == 1 || n == 8 {
					t.Logf("put %d: runs=(%d,%d) evictions=%v near=%d payload=%d", n, a, b, byReason, near, used)
				}
				if a != wantA || b != testBase {
					t.Errorf("put %d: runs=(%d,%d), want (%d,%d)", n, a, b, wantA, testBase)
				}
				if used != budget || int64(entries) != tc.chunksA+2 || byReason != [3]int64{0, 0, n} {
					t.Fatalf("put %d: payload=%d entries=%d evictions=%v", n, used, entries, byReason)
				}
				if near != tc.wantNear {
					t.Errorf("put %d: near = %d, want %d", n, near, tc.wantNear)
				}
			}
			wantChunks(t, c, "B", 0, 20, 0, tc.islandStart+8)
			for i := range tc.chunksA {
				start := (first + i) * testBase
				if got := c.Get("A", start, start+testBase-1); !bytes.Equal(got, pattern(testBase, byte(first+i))) {
					t.Fatalf("wrong bytes in A chunk %d", first+i)
				}
			}
		})
	}
}

// Two more players join a full cache. Neither retention outcome would
// register a near eviction: A's last chunk starts exactly at the new
// share when C joins, and D can reclaim a chunk A has since consumed.
func TestEvictAheadWhenPlayersJoin(t *testing.T) {
	var pl players
	pl.set("A", 100*testBase)
	pl.set("B", 0)
	c := newPlayerCache(6*testBase, syncRun, pl.get)
	for _, i := range []int64{100, 101, 102} {
		putChunk(c, "A", i)
	}
	for _, i := range []int64{0, 4, 5} {
		putChunk(c, "B", i)
	}
	pl.set("C", 0)
	putChunk(c, "C", 0)
	pl.set("A", 101*testBase)
	pl.set("D", 0)
	putChunk(c, "D", 0)

	used, _, entries := c.Stats()
	byReason, near := c.EvictionsByReason(), c.NearPlayerEvictions()
	run := c.CoveredRun("A", 101*testBase, 110*testBase)
	t.Logf("A run=%d evictions=%v near=%d payload=%d", run, byReason, near, used)
	if run != 2*testBase || byReason != [3]int64{0, 1, 1} || near != 0 || used != 6*testBase || entries != 6 {
		t.Error("lost A's prefix or misaccounted evictions as players joined")
	}
	wantChunks(t, c, "B", 0, 5, 0, 4)
	for _, path := range []string{"B", "C", "D"} {
		if got := c.Get(path, 0, testBase-1); !bytes.Equal(got, pattern(testBase, 0)) {
			t.Errorf("wrong first chunk for %s", path)
		}
	}
}

func TestEvictAheadNearEndOfOffsetRange(t *testing.T) {
	// A backward read must keep its fresh bytes even when the only
	// alternative is a short chunk exactly at the player's offset.
	const off = math.MaxInt64 - testBase + 1
	var pl players
	pl.set("A", off)
	c := newPlayerCache(testBase, syncRun, pl.get)
	c.Put("A", off, off+9, pattern(10, 1))
	putChunk(c, "A", 0)
	if c.Exists("A", off) || !c.Exists("A", 0) || c.NearPlayerEvictions() != 1 {
		t.Fatalf("fresh=%t tail=%t near=%d", c.Exists("A", 0), c.Exists("A", off), c.NearPlayerEvictions())
	}
}
