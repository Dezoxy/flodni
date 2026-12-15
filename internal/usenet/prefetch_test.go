package usenet

import (
	"math"
	"testing"
)

type hintSource struct {
	*stubSource
	hints []string
}

func (s *hintSource) Prefetch(id string) { s.hints = append(s.hints, id) }

func TestPrefetchNextDirect(t *testing.T) {
	s := &hintSource{stubSource: articleFixture()}
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Add(t.Context(), []byte(videoNZB))
	if err != nil {
		t.Fatal(err)
	}
	f := r.Files[0]
	if _, err = l.ReadAt(t.Context(), f, make([]byte, 2), 1); err != nil {
		t.Fatal(err)
	}
	if len(s.hints) != 0 {
		t.Fatal("import or ordinary reads prefetched", s.hints)
	}
	calls := len(s.calls)
	for _, tc := range []struct {
		off  int64
		want string
	}{
		{0, "b@example.invalid"}, {3, "b@example.invalid"}, {4, "c@example.invalid"}, {7, "c@example.invalid"},
	} {
		s.hints = nil
		l.PrefetchNext(f, tc.off)
		if len(s.hints) != 1 || s.hints[0] != tc.want {
			t.Fatalf("offset %d: hints %v", tc.off, s.hints)
		}
	}
	s.hints = nil
	for _, off := range []int64{-1, 8, 9, 10, math.MaxInt64} {
		l.PrefetchNext(f, off)
	}
	l.PrefetchNext(nil, 0)
	(&Library{source: s.stubSource}).PrefetchNext(f, 1)
	if len(s.hints) != 0 || len(s.calls) != calls {
		t.Fatalf("unexpected hints %v or reads %v", s.hints, s.calls)
	}
}

func TestPrefetchNextStoredVolumes(t *testing.T) {
	s := &hintSource{stubSource: articleFixture()}
	l := &Library{source: s}
	// The third article in volume one contains only a footer. The first
	// article in volume two contains only a header.
	f := &File{Size: 10, spans: []span{
		{Size: 12, Stride: 4, IDs: []string{"a@test", "b@test", "footer@test"}, Offset: 1, Length: 7},
		{Size: 8, Stride: 4, IDs: []string{"header@test", "c@test"}, Offset: 4, Length: 3},
	}}
	for _, tc := range []struct {
		off  int64
		want string
	}{
		{2, "b@test"}, {3, "c@test"}, {6, "c@test"},
	} {
		s.hints = nil
		l.PrefetchNext(f, tc.off)
		if len(s.hints) != 1 || s.hints[0] != tc.want {
			t.Fatalf("offset %d: hints %v", tc.off, s.hints)
		}
	}
	s.hints = nil
	l.PrefetchNext(f, 7)
	f.spans[1] = span{}
	l.PrefetchNext(f, 6)
	l.PrefetchNext(f, 7)
	f.spans[0].Stride = 0
	l.PrefetchNext(f, 1)
	if len(s.hints) != 0 || len(s.calls) != 0 {
		t.Fatalf("unresolved span reached source: %v %v", s.hints, s.calls)
	}
}
