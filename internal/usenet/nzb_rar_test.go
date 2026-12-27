package usenet

import (
	"bytes"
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
	for _, extra := range []string{"test.r100", "test.s01", "test.s0", "test.r0", "test.s000", "test.ſ00"} {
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

func oldVolumeName(index int) string {
	switch {
	case index == 0:
		return "test.rar"
	case index <= 100:
		return fmt.Sprintf("test.r%02d", index-1)
	default:
		return fmt.Sprintf("test.s%02d", index-101)
	}
}

func TestExtendedOldRARSelection(t *testing.T) {
	var names []string
	for i := range maxVolumes {
		names = append(names, oldVolumeName(i))
	}
	names[101] = "test.S00"
	for _, count := range []int{102, 128} {
		got, err := parseNZB(namedVolumesNZB(names[:count]...))
		if err != nil || len(got) != count || got[101].Name != "test.S00" || got[count-1].Name != names[count-1] {
			t.Fatalf("expected %d volumes through %s: %v", count, names[count-1], err)
		}
	}
	s := articleFixture()
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		index   int
		replace string
		reason  Reason
	}{
		{100, "test.s27", reasonNZBArchiveVolumes},
		{101, "test.s26", reasonNZBInvalid},
		{101, "test.s000", reasonNZBArchiveVolumes},
		{101, "test.ſ00", reasonNZBArchiveVolumes},
		{101, "test.part102.rar", reasonNZBArchiveVolumes},
		{101, "other.s00", reasonNZBArchiveVolumes},
		{101, "Test.s00", reasonNZBArchiveVolumes},
		{101, "../test.s00", reasonNZBInvalid},
		{101, "test.mkv", reasonNZBMixedLayout},
		{101, "test.s00.txt", reasonNZBArchiveVolumes},
	} {
		bad := append([]string(nil), names...)
		bad[tc.index] = tc.replace
		if _, err := l.Add(t.Context(), namedVolumesNZB(bad...)); RejectionReason(err) != tc.reason {
			t.Errorf("replacement %s: got %q, want %q", tc.replace, RejectionReason(err), tc.reason)
		}
	}
	for _, extra := range []string{"test.s27", "test.s00.bak", "test.s2x", "test.sample.mkv"} {
		if _, err := l.Add(t.Context(), namedVolumesNZB(append(names, extra)...)); err == nil {
			t.Errorf("accepted extra file %q", extra)
		}
	}
	for _, stem := range []string{"test ", "test.mkv", "test.r00"} {
		bad := strings.ReplaceAll(string(namedVolumesNZB(names...)), "test.", stem+".")
		if _, err := parseNZB([]byte(bad)); RejectionReason(err) != reasonNZBArchiveVolumes {
			t.Errorf("stem %q: got %q", stem, RejectionReason(err))
		}
	}
	tagged := passwordTagged(string(namedVolumesNZB(names...)))
	_, err = l.Add(t.Context(), []byte(tagged))
	checkDetail(t, err, reasonNZBArchiveVolumes, "")
	_, err = l.Add(t.Context(), []byte(passwordTagged(tagged)))
	checkDetail(t, err, reasonNZBPassword, "")
	if len(s.calls) != 0 || len(s.checks) != 0 || len(l.List()) != 0 {
		t.Fatal("invalid volume family reached provider or catalog")
	}
}

func TestExtendedOldRARSeeks(t *testing.T) {
	const part = 512
	video := make([]byte, maxVolumes*part)
	var split []int
	for i := range video {
		video[i] = byte(i % 251)
		if i > 0 && i%part == 0 {
			split = append(split, i)
		}
	}
	copy(video, "\x1a\x45\xdf\xa3")
	t.Run("RAR4", func(t *testing.T) {
		volumes := rar4FixtureVolumes("video.mkv", video, split...)
		for _, v := range volumes {
			v[10] &^= 0x10 // old volume naming
			sealRAR4Header(v[7:20])
		}
		s, nzb := checkExtendedOldRARSeeks(t, video, volumes)
		for _, fault := range []Reason{reasonArchiveHeader, reasonArchiveMember} {
			l, err := Open(t.TempDir(), s)
			if err != nil {
				t.Fatal(err)
			}
			v := volumes[101]
			if fault == reasonArchiveHeader {
				v[7] ^= 1
			} else {
				v[7] ^= 1 // restore main checksum
				v[20+32] = 'x'
				sealRAR4Header(v[20 : 20+32+len("video.mkv")])
			}
			if r, err := l.Add(t.Context(), nzb); r != nil || RejectionReason(err) != fault || len(l.List()) != 0 || len(s.checks) != 1 {
				t.Fatalf("invalid s00: %q, want %q", RejectionReason(err), fault)
			}
		}
	})
	t.Run("RAR5", func(t *testing.T) {
		volumes := rar5FixtureVolumes("video.mkv", video, "", split...)
		s, nzb := checkExtendedOldRARSeeks(t, video, volumes)
		// Give .s00 the preceding .r99 number with a valid main header CRC.
		copy(volumes[101][8:], rar5TestBlock(1, 0, 3, 100))
		l, err := Open(t.TempDir(), s)
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.Add(t.Context(), nzb)
		checkDetail(t, err, reasonArchiveHeader, "volume_mismatch")
		if r != nil || len(l.List()) != 0 || len(s.checks) != 1 {
			t.Fatal("inconsistent RAR5 volume number reached STAT or publication")
		}
	})
}

func checkExtendedOldRARSeeks(t *testing.T, video []byte, volumes [][]byte) (*stubSource, []byte) {
	t.Helper()
	const stride = 256
	part := len(video) / len(volumes)
	s := &stubSource{articles: map[string]Article{}}
	var xml strings.Builder
	xml.WriteString("<nzb>")
	for i := len(volumes) - 1; i >= 0; i-- {
		v := volumes[i]
		fmt.Fprintf(&xml, `<file subject="%s"><segments>`, oldVolumeName(i))
		for j := range 3 {
			id := fmt.Sprintf("%d-%d@test", i, j)
			s.articles[id] = Article{Data: v[j*stride : min((j+1)*stride, len(v))], Size: int64(len(v)), Begin: int64(j * stride), Part: j + 1, Total: 3}
			fmt.Fprintf(&xml, `<segment number="%d">%s</segment>`, j+1, id)
		}
		xml.WriteString("</segments></file>")
	}
	xml.WriteString("</nzb>")
	dir := t.TempDir()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	nzb := []byte(xml.String())
	release, err := l.Add(t.Context(), nzb)
	if err != nil || len(s.calls) != 2*maxVolumes || len(s.checks) != 1 || len(s.checks[0]) != maxVolumes*3 {
		t.Fatalf("volume probes: %v, %d fetches, %d sweeps", err, len(s.calls), len(s.checks))
	}
	l, err = Open(dir, s)
	if err != nil || l.Get(release.ID) == nil {
		t.Fatalf("reload: %v", err)
	}
	for _, off := range []int{101*part - 17, 0, len(video) - part - 8, part - 1} {
		want := video[off:min(off+part*3, len(video))]
		got := make([]byte, len(want))
		if n, err := l.ReadAt(t.Context(), l.Get(release.ID).Files[0], got, int64(off)); err != nil || n != len(got) || !bytes.Equal(got, want) {
			t.Fatalf("seek at %d: read %d, error %v", off, n, err)
		}
	}
	return s, nzb
}
