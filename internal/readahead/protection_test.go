package readahead

import (
	"math"
	"testing"
)

func protectedCache(chunks int64, positions map[string][]int64) *Cache {
	c := newPlayerCache(chunks*testBase, syncRun, nil)
	c.cfg.PlaybackOffsets = func(path string) []int64 { return positions[path] }
	return c
}

func TestPlaybackProtectionKeepsPartialAndRejectsFreshScans(t *testing.T) {
	const pos = 3<<30 + testBase/2
	positions := map[string][]int64{"play": {pos}}
	c := protectedCache(3, positions)
	for i := range int64(3) {
		putChunk(c, "play", pos/testBase+i)
	}
	for i := range int64(4) {
		putChunk(c, "scan", i)
		putChunk(c, "play", pos/testBase+10+i)
	}
	want := 3*testBase - int64(testBase/2)
	stats := c.PlaybackProtection()
	if got := c.CoveredRun("play", pos, math.MaxInt64); got != want || stats.ProtectedBytes != want ||
		stats.ByPath["play"] != want || stats.Positions != 1 || stats.ProtectedEvictions != 0 || c.Evictions() != 8 {
		t.Fatalf("run=%d protected=%+v evictions=%d", got, stats, c.Evictions())
	}
	// A genuine backwards seek releases the previous window immediately.
	positions["play"] = []int64{2 << 30}
	putChunk(c, "play", (2<<30)/testBase)
	if !c.Exists("play", 2<<30) || c.PlaybackProtection().ProtectedBytes != testBase {
		t.Fatal("old protection survived a seek")
	}
}

func TestPlaybackProtectionSharesByPositionAndLendsUnusedSpace(t *testing.T) {
	const second = 2 << 30
	positions := map[string][]int64{"same": {0, second}, "third": {0}}
	c := protectedCache(6, positions)
	for i := range int64(6) {
		putChunk(c, "same", i)
	}
	if got := c.CoveredRun("same", 0, second); got != 6*testBase {
		t.Fatalf("unused space not borrowed, run=%d", got)
	}
	for i := range int64(2) {
		putChunk(c, "same", second/testBase+i)
		putChunk(c, "third", i)
	}
	stats := c.PlaybackProtection()
	if stats.Positions != 3 || stats.ByPath["same"] != 4*testBase || stats.ByPath["third"] != 2*testBase ||
		stats.ProtectedBytes != 6*testBase || stats.ProtectedEvictions != 0 {
		t.Fatalf("oversubscribed protection = %+v", stats)
	}
	for path, offsets := range positions {
		for _, pos := range offsets {
			if got := c.CoveredRun(path, pos, math.MaxInt64); got != 2*testBase {
				t.Errorf("%s offset %d has %d bytes", path, pos, got)
			}
		}
	}
	positions["same"] = []int64{0, testBase / 2}
	if got := c.PlaybackProtection().ByPath["same"]; got != 2*testBase {
		t.Errorf("overlaps counted twice or island protected, got %d", got)
	}
}

func TestPlaybackProtectionWindow(t *testing.T) {
	for _, tt := range []struct{ budget, count, want int64 }{
		{3 << 30, 2, 128 << 20},
		{256 << 20, 2, 128 << 20},
		{256 << 20, 4, 64 << 20},
		{8 << 20, 8, 1 << 20},
	} {
		if got := protectionWindow(tt.budget, tt.count); got != tt.want {
			t.Errorf("budget %d, positions %d, got %d want %d", tt.budget, tt.count, got, tt.want)
		}
	}
}

func TestDisplacedReportsOnlyUnreadBudgetVictimsWithGeneration(t *testing.T) {
	const path = "movie"
	c := protectedCache(1, map[string][]int64{path: {testBase / 2}, "other": {0}})
	source := c.OpenSource(path, "a", 1, 10*testBase)
	defer source.Release()
	if !source.Bind("a", 1, 10*testBase) {
		t.Fatal("bind")
	}
	generation := source.Generation()
	calls := 0
	c.cfg.Displaced = func(p string, gen uint64, start, end int64) {
		calls++
		if p != path || gen != generation || gen == 0 || start != testBase/2 || end != testBase || c.Exists(p, 0) {
			t.Errorf("unexpected displacement %s, %d, [%d,%d)", p, gen, start, end)
		}
	}
	putChunk(c, path, 0)
	c.Drop(path, 0, testBase)
	putChunk(c, path, 0)
	putChunk(c, "scan", 0)
	putChunk(c, "other", 0)
	if calls != 1 || c.PlaybackProtection().ProtectedEvictions != 1 || !c.Exists("other", 0) {
		t.Fatalf("displacements=%d stats=%+v", calls, c.PlaybackProtection())
	}
}

func TestSourceIdentityTracksBinding(t *testing.T) {
	c := newTestCache(t, testBase)
	o := c.OpenSource("p", "a", 3, 10)
	defer o.Release()
	checkEmpty := func(o *Source) {
		t.Helper()
		if hash, id, size, gen := o.Identity(); hash != "" || id != 0 || size != 0 || gen != 0 {
			t.Fatal("unbound source has an identity")
		}
	}
	checkEmpty(nil)
	checkEmpty(o)
	if !o.Bind("b", 7, 11) {
		t.Fatal("bind")
	}
	if hash, id, size, gen := o.Identity(); hash != "b" || id != 7 || size != 11 || gen == 0 || gen != o.Generation() {
		t.Fatal("wrong resolved identity")
	}
	c.Retire("p")
	checkEmpty(o)
}

func TestPlaybackProtectionReportsWholePayloadWithoutSpillingUnboundData(t *testing.T) {
	c := protectedCache(3, map[string][]int64{"play": {0}})
	c.cfg.Displaced = func(string, uint64, int64, int64) { t.Error("offered an unbound buffer") }
	putChunk(c, "play", 0)
	putChunk(c, "play", 5)
	putChunk(c, "scan", 0)
	stats := c.PlaybackProtection()
	if stats.PayloadBytes != 3*testBase || stats.ProtectedBytes != testBase {
		t.Fatalf("stats %+v", stats)
	}
	putChunk(c, "play", 1)
	putChunk(c, "play", 2)
	if got := c.PlaybackProtection(); got.ProtectedBytes != 3*testBase || got.PayloadBytes != 3*testBase {
		t.Fatalf("stats after pressure %+v", got)
	}
}
