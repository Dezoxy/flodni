package readahead

import (
	"bytes"
	"testing"
)

func TestConditionalFill(t *testing.T) {
	const path = "movie"
	full := pattern(testBase, 1)
	for _, tc := range []struct {
		name           string
		before, during func(*Cache)
		want           []byte
	}{
		{"empty", nil, nil, full},
		{"extend partial", func(c *Cache) { c.Put(path, 8, 15, full[8:16]) }, nil, full},
		{"newer partial", nil, func(c *Cache) { c.Put(path, 0, 7, pattern(8, 2)) }, pattern(8, 2)},
		{"newer complete", nil, func(c *Cache) { c.Put(path, 0, testBase-1, pattern(testBase, 2)) }, pattern(testBase, 2)},
		{"drop missing", nil, func(c *Cache) { c.Drop(path, 0, 1) }, nil},
		{"drop partial", func(c *Cache) { c.Put(path, 0, 7, full[:8]) }, func(c *Cache) { c.Drop(path, 0, 1) }, nil},
		{"chunk changed", nil, func(c *Cache) { c.SetPieceLen(path, 700) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCache(t, 1<<20)
			if tc.before != nil {
				tc.before(c)
			}
			fill, ok := c.PrepareFill(path, 0, testBase)
			if !ok {
				t.Fatal("incomplete chunk rejected")
			}
			if tc.during != nil {
				tc.during(c)
			}
			published := fill.Publish(t.Context(), full)
			if len(c.getShard(path).fills) != 0 {
				t.Fatal("publish left an active fill")
			}
			if used, _, _ := c.Stats(); published != bytes.Equal(tc.want, full) || used != int64(len(tc.want)) {
				t.Fatal("wrong publication or cache accounting")
			}
			if len(tc.want) != 0 && !bytes.Equal(c.Get(path, 0, int64(len(tc.want))-1), tc.want) {
				t.Fatal("wrong bytes after publication")
			}
		})
	}
	c := newTestCache(t, 1<<20)
	c.Put(path, 0, 7, full[:8])
	fill, ok := c.PrepareFill(path, 0, testBase)
	if !ok || fill.Publish(t.Context(), full[:6]) || !bytes.Equal(c.Get(path, 0, 7), full[:8]) {
		t.Fatal("short fill displaced a partial chunk")
	}
	if len(c.getShard(path).fills) != 0 {
		t.Fatal("short publish left an active fill")
	}
	c.Put(path, 8, testBase+7, full)
	if _, ok := c.PrepareFill(path, 0, testBase); ok {
		t.Fatal("accepted a fill that would truncate a demand window")
	}
}

func TestConditionalFillDropIsPathScoped(t *testing.T) {
	c := newTestCache(t, 1<<20)
	c.shardMask = 0 // Force distinct paths onto the same shard.
	const live, cold = "playing", "cold"
	data := pattern(testBase, 1)
	c.Put(live, 0, 0, data[:1])
	partial, ok1 := c.PrepareFill(live, 0, testBase)
	empty, ok2 := c.PrepareFill(live, testBase, 2*testBase)
	stale, ok3 := c.PrepareFill(cold, 0, testBase)
	if !ok1 || !ok2 || !ok3 {
		t.Fatal("missing initial fill")
	}
	if n, b := c.Drop(cold, 0, testBase); n != 0 || b != 0 {
		t.Fatal("cold path was empty")
	}
	if len(c.getShard(cold).fills) != 2 {
		t.Fatal("drop retained a stale ticket or invalidated another path")
	}
	fresh, ok := c.PrepareFill(cold, 0, testBase)
	if !ok || stale.Publish(t.Context(), data) {
		t.Fatal("drop did not fence the old generation")
	}
	stale.Release()
	if !fresh.Publish(t.Context(), data) {
		t.Fatal("stale cleanup invalidated the new generation")
	}
	if !partial.Publish(t.Context(), data) {
		t.Error("unrelated drop blocked repair of a partial key")
	}
	if !empty.Publish(t.Context(), data) {
		t.Error("unrelated drop blocked repair of an empty key")
	}
}

func TestConditionalFillRelease(t *testing.T) {
	c := newTestCache(t, 1<<20)
	const path = "movie"
	abandoned, ok := c.PrepareFill(path, 0, testBase)
	if !ok {
		t.Fatal("missing fill")
	}
	abandoned.Release()
	next, ok := c.PrepareFill(path, 0, testBase)
	abandoned.Release()
	if !ok || len(c.getShard(path).fills) != 1 || abandoned.Publish(t.Context(), pattern(testBase, 1)) {
		t.Fatal("released fill remained active")
	}
	next.Release()
	if len(c.getShard(path).fills) != 0 {
		t.Fatal("abandoned fill left tracking state")
	}
}

func TestTrafficCountsAcceptedFillsAndBudgetEvictions(t *testing.T) {
	c := newTestCache(t, testBase)
	beforeFill, beforeEvict := TrafficTotals()
	data := pattern(testBase, 1)
	write := c.BeginWrite("a", 0, testBase, nil)
	defer write.Release()
	if !write.Store(data[:200]) || !write.Store(data[:700]) || !write.Store(data[:700]) {
		t.Fatal("progressive publication failed")
	}
	c.Drop("a", 0, 1)
	if write.Store(data) {
		t.Fatal("invalidated publication succeeded")
	}
	c.Put("b", 0, 699, data[:700])
	fill, ok := c.PrepareFill("c", 0, testBase)
	if !ok || !fill.Publish(t.Context(), data) {
		t.Fatal("conditional publication failed")
	}
	gotFill, gotEvict := TrafficTotals()
	if gotFill-beforeFill != 700+700+testBase || gotEvict-beforeEvict != 700 {
		t.Fatalf("filled %d, evicted %d", gotFill-beforeFill, gotEvict-beforeEvict)
	}
}
