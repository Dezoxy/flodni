package torr

import (
	"reflect"
	"testing"
)

// Files of a torrent laid end to end, ids as Status() numbers them (1-based, by path):
// file 1 [0,100), file 2 [100,100) (empty), file 3 [100,250), file 4 [250,300).
var spanFiles = []fileExtent{{1, 0, 100}, {2, 100, 0}, {3, 100, 150}, {4, 250, 50}}

func TestSpansOfAPieceInsideOneFile(t *testing.T) {
	got := spansOf(spanFiles, 120, 40)
	want := []FileSpan{{FileID: 3, Lo: 20, Hi: 60, Size: 150}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A piece that straddles two files is two ranges, each relative to its own file; an empty
// file between them has no bytes to drop.
func TestSpansOfAPieceAcrossAFileBoundary(t *testing.T) {
	got := spansOf(spanFiles, 90, 30)
	want := []FileSpan{
		{FileID: 1, Lo: 90, Hi: 100, Size: 100},
		{FileID: 3, Lo: 0, Hi: 20, Size: 150},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSpansOfAPieceAtTheEndOfTheTorrentAreClipped(t *testing.T) {
	got := spansOf(spanFiles, 240, 100) // the piece claims more than the torrent holds
	want := []FileSpan{
		{FileID: 3, Lo: 140, Hi: 150, Size: 150},
		{FileID: 4, Lo: 0, Hi: 50, Size: 50},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSpansOfNothing(t *testing.T) {
	for name, tc := range map[string]struct{ off, n int64 }{
		"an empty piece": {10, 0}, "a negative offset": {-5, 10}, "past the end": {300, 10},
	} {
		if got := spansOf(spanFiles, tc.off, tc.n); len(got) != 0 {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	if got := spansOf(nil, 0, 10); len(got) != 0 {
		t.Errorf("no files: got %+v", got)
	}
}

// A torrent that is not loaded has no files: nothing to drop, no panic.
func TestFileSpansOfAMissingTorrent(t *testing.T) {
	var tr *Torrent
	if got := tr.FileSpans(0, 10); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
	if got := (&Torrent{}).FileSpans(0, 10); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}
