package readahead

import (
	"bytes"
	"math"
	"testing"
)

func TestSourceLifetimeAndRemap(t *testing.T) {
	c := newTestCache(t, 1<<20)
	const p = "movie"
	original := c.OpenSource(p, "", 0, 0)
	pending := c.OpenSource(p, "", 0, 0)
	if !original.Bind("A", 1, 100) {
		t.Fatal("first bind")
	}
	first := c.BeginWrite(p, 0, 8, original)
	if !first.Store([]byte("AA")) {
		t.Fatal("initial partial")
	}
	sibling := c.OpenSource(p, "", 0, 0)
	if !sibling.Bind("A", 1, 100) || !first.Store([]byte("AAAA")) {
		t.Fatal("same source reopen invalidated progress")
	}
	newer := c.OpenSource(p, "", 0, 0)
	if !newer.Bind("B", 1, 100) || pending.Bind("A", 1, 100) || c.Exists(p, 0) || first.Store([]byte("AAAAAA")) {
		t.Fatal("older source survived replacement")
	}
	if c.BeginWrite(p, 0, 8, original) != nil {
		t.Fatal("stale handle registered a new write")
	}
	retained := newer.Retain()
	newer.Release()
	current := c.BeginWrite(p, 0, 8, retained)
	if !current.Store([]byte("B")) {
		t.Fatal("released creator blocked its shared pump")
	}
	c.Drop(p, 3, 7)
	if current.Store([]byte("BBBB")) {
		t.Fatal("late callback restored invalid range")
	}
	current.Release()
	c.Drop(p, 0, math.MaxInt64)
	current = c.BeginWrite(p, 0, 8, retained)
	if !current.Store([]byte("B")) {
		t.Fatal("ordinary drop retired the live source")
	}
	c.Retire(p)
	if c.BeginWrite(p, 0, 8, retained) != nil || current.Store([]byte("BB")) {
		t.Fatal("retired source wrote again")
	}
	fresh := c.OpenSource(p, "", 0, 0)
	if !fresh.Bind("B", 1, 100) {
		t.Fatal("same target after retirement")
	}
	first.Release()
	current.Release()
	original.Release()
	sibling.Release()
	pending.Release()
	retained.Release()
	last := c.BeginWrite(p, 0, 8, fresh)
	fresh.Release()
	if !last.Store([]byte("B")) {
		t.Fatal("completion after ordinary close")
	}
	last.Release()
	c.Drop(p, 0, 1)
	if s := c.getShard(p); len(s.sources) != 0 || len(s.fills) != 0 {
		t.Fatal("leaked cache source or writer")
	}
}

func TestSourceOutOfOrderOpen(t *testing.T) {
	c := newTestCache(t, 1<<20)
	const p = "file"
	old, newer := c.OpenSource(p, "", 0, 0), c.OpenSource(p, "", 0, 0)
	if !newer.Bind("B", 2, 123) || old.Bind("A", 2, 123) {
		t.Fatal("slow open revived replaced source")
	}
	late := c.OpenSource(p, "", 0, 0)
	c.Retire(p)
	if late.Bind("C", 1, 123) {
		t.Fatal("late resolution after unlink")
	}
	old.Release()
	newer.Release()
	late.Release()
}

func TestSourceConcurrentSameFileReplacement(t *testing.T) {
	c := newTestCache(t, 1<<20)
	first := c.OpenSource("file", "", 0, 0)
	defer first.Release()
	first.Bind("A", 1, 100)
	pending, newer := c.OpenSource("file", "", 0, 0), c.OpenSource("file", "", 0, 0)
	defer pending.Release()
	defer newer.Release()
	if !newer.Bind("B", 1, 100) || !pending.Bind("B", 1, 100) {
		t.Fatal("same replacement resolved out of order")
	}
}

func TestSourceDropDuringCopy(t *testing.T) {
	c := newTestCache(t, 1<<20)
	const path = "movie"
	src := c.OpenSource(path, "", 0, 0)
	defer src.Release()
	src.Bind("A", 1, 100)
	first := c.BeginWrite(path, 0, 8, src)
	defer first.Release()
	second := c.BeginWrite(path, 8, 16, src)
	defer second.Release()
	budget := c.cfg.Budget
	c.cfg.Budget = func() int64 {
		c.cfg.Budget = budget
		c.Drop(path, 4, 8)
		return budget()
	}
	if first.Store([]byte("AAAA")) || !second.Store([]byte("BBBB")) {
		t.Fatal("overlap was not checked after copy, or adjacent write lost")
	}
}

func TestSourceProgressiveReplacementIsPathScoped(t *testing.T) {
	c := newTestCache(t, 1<<20)
	c.shardMask = 0 // Force both paths onto the same shard.
	const path, other = "movie", "episode"
	begin := func(path, hash string) *Fill {
		t.Helper()
		src := c.OpenSource(path, hash, 1, testBase)
		t.Cleanup(src.Release)
		if !src.Bind(hash, 1, testBase) {
			t.Fatalf("bind %s", hash)
		}
		return c.BeginWrite(path, 0, testBase, src)
	}
	a, b, sibling := pattern(testBase, 1), pattern(testBase, 2), pattern(testBase, 3)
	old, live := begin(path, "A"), begin(other, "C")
	defer live.Release()
	if !old.Store(a[:128]) || !live.Store(sibling[:128]) {
		t.Fatal("initial partial writes failed")
	}
	current := begin(path, "B")
	defer current.Release()
	if !current.Store(b) || !bytes.Equal(c.Get(other, 0, 127), sibling[:128]) {
		t.Fatal("replacement failed or removed the unrelated partial")
	}
	if old.Store(a) {
		t.Fatal("late A callback overwrote B")
	}
	old.Release()
	if !live.Store(sibling[:512]) || !live.Store(sibling) {
		t.Fatal("replacement interrupted the unrelated writer")
	}
	if !bytes.Equal(c.Get(path, 0, testBase-1), b) || !bytes.Equal(c.Get(other, 0, testBase-1), sibling) {
		t.Fatal("full reread did not match both current files")
	}
}
