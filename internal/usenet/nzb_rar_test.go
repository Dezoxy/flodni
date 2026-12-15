package usenet

import (
	"fmt"
	"strings"
	"testing"
)

func namedVolumesNZB(names ...string) []byte {
	var input strings.Builder
	input.WriteString("<nzb>")
	for i, name := range names {
		fmt.Fprintf(&input, `<file subject='[post] "%s" yEnc (1/1)'><segments><segment number="1">%d@example.invalid</segment></segments></file>`, name, i)
	}
	input.WriteString("</nzb>")
	return []byte(input.String())
}

func TestParseNZBRAROrder(t *testing.T) {
	for _, tc := range []struct {
		names []string
		order []int
	}{
		{[]string{"test.R01", "TEST.rar", "test.r00"}, []int{1, 2, 0}},
		{[]string{"movie.part02.RAR", "movie.nfo", "MOVIE.PART01.rar", "movie.vol00+01.par2", "movie.rar.par2"}, []int{2, 0}},
	} {
		got, err := parseNZB(namedVolumesNZB(tc.names...))
		if err != nil || len(got) != len(tc.order) {
			t.Fatalf("parse %q: %v, %v", tc.names, got, err)
		}
		for i, idx := range tc.order {
			vol := got[i]
			if vol.Name != tc.names[idx] || len(vol.IDs) != 1 || vol.IDs[0] != fmt.Sprintf("%d@example.invalid", idx) {
				t.Fatalf("wrong volume or article at %d: %+v", i, vol)
			}
		}
	}
}

func TestParseNZBRARLimits(t *testing.T) {
	var names []string
	for i := 128; i >= 1; i-- {
		names = append(names, fmt.Sprintf("test.part%d.rar", i))
	}
	records, err := parseNZB(namedVolumesNZB(names...))
	if err != nil || len(records) != 128 || records[9].Name != "test.part10.rar" || records[127].Name != names[0] {
		t.Fatal("expected 128 naturally ordered volumes", err)
	}
	if _, err := parseNZB(namedVolumesNZB(append(names, "test.part129.rar")...)); err == nil {
		t.Error("accepted 129 volumes")
	}
}

func TestParseNZBRAROldStyleLimits(t *testing.T) {
	names := []string{"test.rar"}
	for i := 99; i >= 0; i-- {
		names = append(names, fmt.Sprintf("test.r%02d", i))
	}
	records, err := parseNZB(namedVolumesNZB(names...))
	if err != nil || len(records) != 101 || records[1].Name != "test.r00" || records[100].Name != "test.r99" {
		t.Fatal("expected .rar and .r00 through .r99", err)
	}
	for _, extra := range []string{"test.r100", "test.s00", "test.r0"} {
		if _, err := parseNZB(namedVolumesNZB(append(names, extra)...)); err == nil {
			t.Errorf("accepted extra volume %q", extra)
		}
	}
}

func TestParseNZBRejectRARBeforeFetch(t *testing.T) {
	s := articleFixture()
	lib, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]string{
		{"a.rar"}, {"a.r00", "a.r01"}, {"a.rar", "a.r01"}, {"a.rar", "b.r00"},
		{"a.rar", "a.r00", "a.R00"}, {"a.rar", "a.r00", "a.s00"},
		{"a.part1.rar", "a.part3.rar"}, {"a.part2.rar", "a.part3.rar"},
		{"a.part0.rar", "a.part1.rar"}, {"a.part1.rar", "a.part01.rar"},
		{"a.part1.rar", "b.part2.rar"}, {"a.part1.rar", "a.r00"},
		{"a.part1.rar", "a.part2.rar", "a.rar", "a.r00"},
		{"a.rar", "a.r00", "trailer.mp4"}, {"intro.mkv", "a.rar", "a.r00"},
		{"a.rar", "a.r00", "a.7z"}, {"a.rar", "a.r00", "a.zip.001"},
		{"a.rar", "a.r00", "b.tar.gz"}, {"a.part1.rar", "a.part999999999999999999999.rar"},
		{"../a.rar", "../a.r00"}, {"a/b.rar", "a/b.r00"}, {`a\b.rar`, `a\b.r00`},
		{" a.rar", " a.r00"}, {"a.rar ", "a.r00 "}, {"a:b.rar", "a:b.r00"},
	} {
		if _, err := lib.Add(t.Context(), namedVolumesNZB(names...)); err == nil {
			t.Errorf("accepted %q", names)
		}
	}
	if len(s.calls) != 0 || len(lib.List()) != 0 {
		t.Fatal("invalid volume family reached source or catalog")
	}
}
