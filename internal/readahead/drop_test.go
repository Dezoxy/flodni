package readahead

import (
	"sync/atomic"
	"testing"
)

// shardTotals sums the per-shard byte counts, which must always equal c.used.
func shardTotals(c *Cache) (total int64) {
	for _, s := range c.shards {
		s.mu.RLock()
		total += s.total
		s.mu.RUnlock()
	}
	return total
}

func TestDropRemovesOnlyTheOverlappingChunksOfThatPath(t *testing.T) {
	c := newTestCache(t, 1<<20)
	for i := int64(0); i < 4; i++ { // chunks [0,1023] ... [3072,4095]
		c.Put("a", i*testBase, (i+1)*testBase-1, pattern(testBase, byte(i)))
	}
	c.Put("b", 1024, 2047, pattern(testBase, 9)) // the same offsets, another path

	// [1500, 2100) touches chunk 1 [1024,2047] and chunk 2 [2048,3071], not 0 or 3.
	chunks, dropped := c.Drop("a", 1500, 2100)
	if chunks != 2 || dropped != 2*testBase {
		t.Fatalf("Drop = (%d chunks, %d bytes), want (2, %d)", chunks, dropped, 2*testBase)
	}
	for _, tc := range []struct {
		path string
		off  int64
		want bool
	}{
		{"a", 0, true}, {"a", 1024, false}, {"a", 2048, false}, {"a", 3072, true}, {"b", 1024, true},
	} {
		if got := c.Exists(tc.path, tc.off); got != tc.want {
			t.Errorf("Exists(%s, %d) = %v, want %v", tc.path, tc.off, got, tc.want)
		}
	}
	if used, want := atomic.LoadInt64(&c.used), int64(3*testBase); used != want {
		t.Errorf("used = %d, want %d", used, want)
	}
	if total := shardTotals(c); total != atomic.LoadInt64(&c.used) {
		t.Errorf("shard totals %d differ from used %d", total, atomic.LoadInt64(&c.used))
	}
	if bytes, _, entries := c.Stats(); bytes != 3*testBase || entries != 3 {
		t.Errorf("Stats = (%d bytes, %d entries), want (%d, 3)", bytes, entries, 3*testBase)
	}
}

// The range is half-open: a chunk that ends exactly at off, or starts exactly at end, is not
// part of it.
func TestDropRangeIsHalfOpen(t *testing.T) {
	c := newTestCache(t, 1<<20)
	c.Put("a", 0, testBase-1, pattern(testBase, 1))
	c.Put("a", testBase, 2*testBase-1, pattern(testBase, 2))
	c.Put("a", 2*testBase, 3*testBase-1, pattern(testBase, 3))

	if chunks, _ := c.Drop("a", testBase, 2*testBase); chunks != 1 {
		t.Fatalf("dropped %d chunks, want exactly the middle one", chunks)
	}
	if !c.Exists("a", 0) || c.Exists("a", testBase) || !c.Exists("a", 2*testBase) {
		t.Fatal("the neighbours of the range must stay")
	}
	if chunks, bytes := c.Drop("a", 5, 5); chunks != 0 || bytes != 0 {
		t.Fatalf("an empty range dropped (%d, %d)", chunks, bytes)
	}
	if chunks, bytes := c.Drop("nothing", 0, 1<<20); chunks != 0 || bytes != 0 {
		t.Fatalf("an unknown path dropped (%d, %d)", chunks, bytes)
	}
}

func TestDroppedChunkIsGoneForReadersAndItsBufferIsReused(t *testing.T) {
	c := newTestCache(t, 1<<20)
	c.Put("a", 0, testBase-1, pattern(testBase, 1))
	if !c.Covered("a", 0, testBase-1) {
		t.Fatal("setup: not covered")
	}
	c.Drop("a", 0, testBase)
	if c.Covered("a", 0, testBase-1) || c.Get("a", 0, testBase-1) != nil || c.CopyTo("a", 0, 9, make([]byte, 10)) != 0 {
		t.Fatal("a dropped chunk is still served")
	}
	if got := c.MaxCachedOffset("a"); got != 0 {
		t.Fatalf("MaxCachedOffset = %d after the last chunk went", got)
	}
	// The pool takes the buffer back: the next Put of the same size needs no new one.
	select {
	case <-c.pool:
	default:
		t.Fatal("the dropped chunk's buffer was not recycled")
	}
}
