package usenet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClearManifestFormatAndIdentityUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		record   record
		metadata string
		id       string
	}{
		{"direct", record{Name: "main.mkv", Size: 9, Stride: 5, IDs: []string{"a@example.invalid", "b@example.invalid"}},
			`[{"name":"main.mkv","size":9,"stride":5,"ids":["a@example.invalid","b@example.invalid"]}]`,
			"4ba3f54f42641718ea8a4e45db43700ee34b08b45b00981baac092188694bd19"},
		{"stored archive", storedRecord(),
			`[{"name":"main.mkv","size":9,"spans":[{"size":10,"stride":4,"ids":["a@example.invalid","b@example.invalid","c@example.invalid"],"offset":1,"length":6},{"size":5,"stride":5,"ids":["d@example.invalid"],"offset":1,"length":3}]}]`,
			"149179393b0c823ad0cb17a6948cd9b5ccd8e52f711e11ad4832066486a90fc7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &Library{}
			id, data, err := lib.encodeManifest([]record{tc.record}, nil)
			if err != nil || string(data) != tc.metadata || id != tc.id {
				t.Fatal("previous canonical manifest encoding or release identity changed")
			}
		})
	}
}

func storedRecord() record {
	return record{Name: "main.mkv", Size: 9, Spans: []span{
		{Size: 10, Stride: 4, IDs: []string{"a@example.invalid", "b@example.invalid", "c@example.invalid"}, Offset: 1, Length: 6},
		{Size: 5, Stride: 5, IDs: []string{"d@example.invalid"}, Offset: 1, Length: 3},
	}}
}

func openSaved(t *testing.T, s Fetcher, records ...record) (*Library, error) {
	t.Helper()
	dir := t.TempDir()
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, manifestID(data)+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return Open(dir, s)
}

func TestStoredManifestValidationOnRestart(t *testing.T) {
	s := articleFixture()
	for name, change := range map[string]func(*record){
		"direct IDs":        func(r *record) { r.IDs = []string{"e@example.invalid"} },
		"direct stride":     func(r *record) { r.Stride = 1 },
		"short":             func(r *record) { r.Size-- },
		"long":              func(r *record) { r.Size++ },
		"single volume":     func(r *record) { r.Spans = r.Spans[:1]; r.Size = 6 },
		"missing header":    func(r *record) { r.Spans[0].Offset = 0 },
		"negative offset":   func(r *record) { r.Spans[0].Offset = -1 },
		"huge offset":       func(r *record) { r.Spans[0].Offset = math.MaxInt64 },
		"huge length":       func(r *record) { r.Spans[0].Length = math.MaxInt64 },
		"bad stride":        func(r *record) { r.Spans[0].Stride = 0 },
		"repeated article":  func(r *record) { r.Spans[1].IDs[0] = r.Spans[0].IDs[0] },
		"oversized article": func(r *record) { r.Spans[1].Stride = MaxArticleBytes + 1 },
		"negative length":   func(r *record) { r.Spans[1].Length = -1 },
		"bad article":       func(r *record) { r.Spans[1].IDs[0] = "invalid" },
		"invalid geometry":  func(r *record) { r.Spans[0].Size = 6 },
		"outside volume":    func(r *record) { r.Spans[1].Offset = 3 },
		"empty span":        func(r *record) { r.Spans[1].Length = 0; r.Size = 6 },
	} {
		t.Run(name, func(t *testing.T) {
			r := storedRecord()
			change(&r)
			if l, err := openSaved(t, s, r); err != nil || len(l.List()) != 0 || l.Status().Invalid != 1 {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
	if l, err := openSaved(t, s, storedRecord(), record{Name: "other.mp4", Stride: 4, Size: 4, IDs: []string{"e@example.invalid"}}); err != nil || len(l.List()) != 0 || l.Status().Invalid != 1 {
		t.Fatal("mixed release accepted")
	}
	if len(s.calls) != 0 {
		t.Fatal("restart fetched articles")
	}
}

func TestStoredManifestSeeks(t *testing.T) {
	s := articleFixture()
	s.articles["d@example.invalid"] = Article{Data: []byte("_xyz!"), Size: 5, Part: 1}
	l, err := openSaved(t, s, storedRecord())
	if err != nil {
		t.Fatal(err)
	}
	f := l.List()[0].Files[0]
	if len(s.calls) != 0 {
		t.Fatal("restart fetched articles")
	}
	for _, tc := range []struct {
		off         int64
		want, calls string
	}{
		{7, "yz", "d@example.invalid"},
		{1, "\xdf\xa3abcxyz", "a@example.invalid,b@example.invalid,d@example.invalid"},
		{4, "bcxyz", "b@example.invalid,d@example.invalid"},
		{9, "", ""},
	} {
		s.calls = nil
		var buf [10]byte
		n, err := l.ReadAt(t.Context(), f, buf[:], tc.off)
		if err != io.EOF || string(buf[:n]) != tc.want || strings.Join(s.calls, ",") != tc.calls {
			t.Fatalf("offset %d: got %q with %v from %v", tc.off, buf[:n], err, s.calls)
		}
	}
}

func TestDirectProbeRejectsBeforeTailFetch(t *testing.T) {
	s := articleFixture()
	s.articles["a@example.invalid"] = Article{Data: []byte("RAR!"), Part: 1, Size: 10}
	delete(s.articles, "c@example.invalid")
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrUnsupported) || len(s.calls) != 1 {
		t.Fatalf("invalid signature: %v, fetches %v", err, s.calls)
	}
}

func TestStoredManifestLimits(t *testing.T) {
	// Keep every span individually valid to exercise the aggregate limits.
	r := record{Name: "main.mkv"}
	for i := range maxVolumes + 1 {
		r.Spans = append(r.Spans, span{Size: 6, Stride: 6, IDs: []string{fmt.Sprintf("%d@test", i)}, Offset: 1, Length: 4})
		r.Size += 4
		if validRecords([]record{r}) != (i > 0 && i < maxVolumes) {
			t.Fatalf("volume limit at %d", i+1)
		}
	}
	r = storedRecord()
	ids := make([]string, maxSegments)
	for i := range ids {
		ids[i] = fmt.Sprintf("%d@test", i)
	}
	r.Spans[0] = span{Size: maxSegments - 1, Stride: 1, IDs: ids[:maxSegments-1], Offset: 1, Length: 6}
	if !validRecords([]record{r}) {
		t.Fatal("segment limit rejected")
	}
	r.Spans[0].IDs = ids
	r.Spans[0].Size++
	if validRecords([]record{r}) {
		t.Fatal("ignored aggregate segment limit")
	}
}
