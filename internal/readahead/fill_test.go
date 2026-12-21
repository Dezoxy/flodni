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
	c.Put(path, 8, testBase+7, full)
	if _, ok := c.PrepareFill(path, 0, testBase); ok {
		t.Fatal("accepted a fill that would truncate a demand window")
	}
}
