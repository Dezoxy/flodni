package usenet

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func countedSubjectNZB(subject string) []byte {
	return []byte(strings.Replace(videoNZB, `[01/01] "test file.mkv" yEnc (1/3)`, subject, 1))
}

func TestCountedSubjectAdmission(t *testing.T) {
	// The subject and NZB wire sizes are not decoded byte counts.
	for _, subject := range []string{
		"test.file.mkv 987 bytes yEnc (1/3)",
		"[01/02] test.file.mkv yEnc (1/3)",
		"[02/02] - test.file.mkv 987 Bytes YENC (01/03)",
		"[01/02] - test.file.mkv yEnc (2/3)",
	} {
		t.Run(subject, func(t *testing.T) {
			source := articleFixture()
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			release, err := lib.Add(t.Context(), countedSubjectNZB(subject))
			if err != nil || len(release.Files) != 1 || release.Files[0].Name != "test.file.mkv" || release.Files[0].Size != 10 {
				t.Fatalf("admission: %v, %v", release, err)
			}
			if !slices.Equal(source.calls, []string{"a@example.invalid", "c@example.invalid"}) || len(source.checks) != 1 ||
				!slices.Equal(source.checks[0], []string{"a@example.invalid", "b@example.invalid", "c@example.invalid"}) {
				t.Fatalf("unexpected probes or checks: %v %v", source.calls, source.checks)
			}
			buf := make([]byte, 6)
			if n, err := lib.ReadAt(t.Context(), release.Files[0], buf, 3); n != 6 || err != nil || string(buf) != "\xa3abcde" {
				t.Fatalf("cross-article read: %x %v", buf, err)
			}
			plain, err := lib.Add(t.Context(), countedSubjectNZB("test.file.mkv"))
			if err != nil || plain.ID != release.ID {
				t.Fatalf("decorations changed release identity: %v", err)
			}
		})
	}
}

func TestCountedSubjectBoundaries(t *testing.T) {
	longest := strings.Repeat("x", 251) + ".mp4"
	for _, tc := range []struct{ subject, want string }{
		{"[2048/2048] - " + longest + " 9223372036854775807 bytes yEnc (200000/200000)", longest},
		{"[1/1] Árvore_3-4.MP4 yEnc (1/1)", "Árvore_3-4.MP4"},
		{"clip.rar.par2 20 bytes yEnc (1/1)", "clip.rar.par2"},
		{`[1/2] "clip yEnc 100 bytes.mkv" yEnc (1/3)`, "clip yEnc 100 bytes.mkv"},
		{"plain file.mkv yEnc (1/3)", "plain file.mkv"},
	} {
		if got, err := postedName(tc.subject); err != nil || got != tc.want {
			t.Errorf("subject %q: got %q, %v", tc.subject, got, err)
		}
	}
}

func TestCountedSubjectCannotOverrideArticleGeometry(t *testing.T) {
	source := articleFixture()
	last := source.articles["c@example.invalid"]
	last.Begin--
	source.articles["c@example.invalid"] = last
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	_, err = lib.Add(t.Context(), countedSubjectNZB("clip.mkv 10 bytes yEnc (1/3)"))
	if RejectionReason(err) != reasonBoundaryGeometry || len(source.checks) != 0 || len(lib.List()) != 0 {
		t.Fatalf("bad endpoint accepted or checked: %v", err)
	}
}

func TestCountedSubjectRAR(t *testing.T) {
	video, volumes := fixtureVolumes()
	source, nzb := fixtureVolumeNZB(volumes)
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	// Posting counters deliberately run opposite to the volume numbers.
	for i := 1; i <= 3; i++ {
		quoted := fmt.Sprintf(`"fixture.part%02d.rar"`, i)
		posted := fmt.Sprintf("[0%d/03] - fixture.part%02d.rar 998 bytes", 4-i, i)
		nzb = bytes.Replace(nzb, []byte(quoted), []byte(posted), 1)
	}
	release, err := lib.Add(t.Context(), nzb)
	if err != nil || len(release.Files) != 1 || release.Files[0].Size != int64(len(video)) {
		t.Fatalf("archive admission: %v %v", release, err)
	}
	buf := make([]byte, 16)
	if n, err := lib.ReadAt(t.Context(), release.Files[0], buf, 1017); n != len(buf) || err != nil || !bytes.Equal(buf, video[1017:1033]) {
		t.Fatalf("cross-volume read: %x %v", buf, err)
	}
}

func TestCountedSubjectRejectedBeforeProvider(t *testing.T) {
	source := articleFixture()
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{
		"[01/02] - ../clip.mkv yEnc (1/3)",
		"[01/02] - dir/clip.mkv yEnc (1/3)",
		"dir\\clip.mkv 123 bytes yEnc (1/3)",
		"C:clip.mkv 123 bytes yEnc (1/3)",
		".clip.mkv 123 bytes yEnc (1/3)",
		"clip&#9;file.mkv 123 bytes yEnc (1/3)",
		strings.Repeat("x", 252) + ".mkv 123 bytes yEnc (1/3)",
		"first.mp4 second.mkv 123 bytes yEnc (1/3)",
		"first.mp4-second.mkv 123 bytes yEnc (1/3)",
		"[1/2] first.rar.second.mp4 yEnc (1/3)",
		"[1/2] first.mkv_second.part01.rar yEnc (1/3)",
		"[1/2049] clip.mkv yEnc (1/3)",
		"[01/02] first.mkv - second.mp4 yEnc (1/3)",
		"[01/02] clip.mkv yEnc (1/3) second.mp4",
		"clip.mkv 123 bytes yEnc (1/3) second.nfo",
		"clip.mkv 123 bytes yEnc (1/3) yEnc (1/3)",
		"[01/02] clip.mkv 12 bytes 34 bytes yEnc (1/3)",
		"[00/02] clip.mkv yEnc (1/3)",
		"[03/02] clip.mkv yEnc (1/3)",
		"[01/02] clip.mkv yEnc (4/3)",
		"clip.mkv 0 bytes yEnc (1/3)",
		"clip.mkv 123 bytes yEnc (0/3)",
		"clip.mkv 123 bytes yEnc (1/0)",
		"clip.mkv 123 bytes yEnc (1/200001)",
		"clip.mkv 9223372036854775808 bytes yEnc (1/3)",
		"clip.mkv 123 bytes yEnc (1/3",
		"clip.mkv 123 bytes yEnc",
		"opaque 123 bytes yEnc (1/3)",
	} {
		if _, err := lib.Add(t.Context(), countedSubjectNZB(subject)); err == nil {
			t.Errorf("accepted %q", subject)
		}
	}
	for _, tc := range []struct{ subject, detail string }{
		{"[1/2] clip.sample.MKV yEnc (1/3)", "samples_only"},
		{"clip.avi 123 bytes yEnc (1/3)", "unknown_suffix"},
		{"opaque 123 bytes yEnc (1/3)", "opaque_or_ambiguous"},
	} {
		_, err := lib.Add(t.Context(), countedSubjectNZB(tc.subject))
		checkDetail(t, err, reasonNZBNoVideo, tc.detail)
	}
	noSample := strings.Replace(string(countedSubjectNZB("clip.nfo 42 bytes yEnc (1/3)")), "sample.mkv", "clip.sfv", 1)
	_, err = lib.Add(t.Context(), []byte(noSample))
	checkDetail(t, err, reasonNZBNoVideo, "sidecars_only")

	for _, tc := range []struct {
		other  string
		reason Reason
	}{
		{"[1/2] - other.part01.rar yEnc (1/1)", reasonNZBMixedLayout},
		{"clip.mkv 999 bytes yEnc (1/1)", reasonNZBInvalid},
		{"bad.mkv other.mp4 999 bytes yEnc (1/1)", reasonNZBSubject},
	} {
		input := strings.Replace(string(countedSubjectNZB("clip.mkv")), "sample.mkv", tc.other, 1)
		if _, err := lib.Add(t.Context(), []byte(input)); RejectionReason(err) != tc.reason {
			t.Errorf("second file %q: %v", tc.other, err)
		}
	}
	gap := strings.Replace(string(countedSubjectNZB("[1/2] set.part01.rar yEnc (1/3)")), "sample.mkv", "set.part03.rar 99 bytes yEnc (1/1)", 1)
	if _, err := lib.Add(t.Context(), []byte(gap)); RejectionReason(err) != reasonNZBArchiveVolumes {
		t.Fatalf("volume gap: %v", err)
	}
	if len(source.calls) != 0 || len(source.checks) != 0 || len(lib.List()) != 0 {
		t.Fatal("failed selection reached the provider or catalog")
	}
}

func TestCountedSubjectLegacySidecars(t *testing.T) {
	for _, subject := range []string{
		"Release Info.nfo 42 bytes yEnc (1/1)",
		"Release Info.nfo 42 bytes yEnc",
		"[01/02] Release Info.par2 yEnc",
		"[01/02] Release.sfv yEnc",
		"[01/02] Release Info.par2 yEnc (1/1)",
		"[01/02]  Release Info.par2 yEnc (1/1)",
		"[01/02] -   Release.nfo yEnc (1/1)",
		"[01/02]  -  Release Info.par2 yEnc (1/1)",
		"[01/02]  Release.sfv 42 bytes yEnc (1/1) ",
		"[01/02] Release Info.par2 yEnc (1/1) ",
		"[01/02] Release Info.par2 yEnc (1/1) 12345",
		"[01/02] - Release Info.sfv yEnc (1/1) - 42 bytes",
		"Release Info.nfo 42 bytes yEnc [1/1]",
		"[01/02] Release Info.nfo yEnc 42 bytes (1/1)",
		"[01/02] Release Info.nfo yEnc (1/1) [42 bytes]",
		"[01/02] Release.par2 yEnc (1/1) ",
		"[01/02] - Release Info.sfv 42 bytes yEnc (1/1)",
		"[01/02] Release Info.mkv.par2 yEnc (1/1)",
		"[01/02] Release Info.vol00+01.par2 yEnc (1/1)",
	} {
		t.Run(subject, func(t *testing.T) {
			source := articleFixture()
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			_, direct := directTaggedFixture(".mkv")
			tagged := passwordTagged(taggedExtraFile(direct, subject))
			if _, err := lib.Add(t.Context(), []byte(tagged)); RejectionReason(err) != reasonNZBPassword || len(source.calls) != 0 || len(source.checks) != 0 {
				t.Errorf("changed tagged selection: %v", err)
			}
			nzb := strings.Replace(videoNZB, "sample.mkv", subject, 1)
			release, err := lib.Add(t.Context(), []byte(nzb))
			if err != nil || len(release.Files) != 1 || release.Files[0].Name != "test file.mkv" {
				t.Fatalf("sidecar prevented admission: %v", err)
			}
			if !slices.Equal(source.calls, []string{"a@example.invalid", "c@example.invalid"}) || len(source.checks) != 1 || len(source.checks[0]) != 3 {
				t.Fatalf("sidecar affected provider calls: %v %v", source.calls, source.checks)
			}
		})
	}
}

func TestCountedSubjectEmbeddedArchives(t *testing.T) {
	source := articleFixture()
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"rar", "7z", "zip", "tar", "gz", "tgz", "bz2", "xz", "zst", "cab", "arj", "ISO", "r0", "Z123", "001", "0001", "12345", "1900", "2099"} {
		subject := "[1/2] first." + suffix + "-second.mkv yEnc (1/3)"
		if _, err := lib.Add(t.Context(), countedSubjectNZB(subject)); RejectionReason(err) != reasonNZBSubject {
			t.Errorf("embedded %s: %v", suffix, err)
		}
	}
	for _, subject := range []string{
		"first.001.second.mkv 987 bytes yEnc (1/3)",
		"first.0001.second.mkv 987 bytes yEnc (1/3)",
		"first.1899.second.mkv 987 bytes yEnc (1/3)",
		"first.2100.second.mkv 987 bytes yEnc (1/3)",
		"first.2020.other.7z-second.mkv 987 bytes yEnc (1/3)",
		"first.2020.001.second.mkv 987 bytes yEnc (1/3)",
		"first.2025.x265.001.second.mkv 987 bytes yEnc (1/3)",
		"first.x264.2025.zip-second.mkv 987 bytes yEnc (1/3)",
		"first.x266.second.mkv 987 bytes yEnc (1/3)",
		"first.x265-second.mkv 987 bytes yEnc (1/3)",
		"[01/02] Movie Title.mkv yEnc (1/1)",
		"[01/02]  movie.mkv yEnc (1/1)",
		"[01/02]  movie.part01.rar yEnc (1/1)",
		"[01/02]  ../Release Info.nfo yEnc (1/1)",
		"[01/02]  .hidden.par2 yEnc (1/1)",
		"[01/02] -  .hidden.sfv yEnc (1/1)",
		"[01/02]  - .hidden.nfo yEnc (1/1)",
		"[01/02]  movie.mkv Release Info.par2 yEnc (1/1)",
		"[01/02]  first.nfo second.sfv yEnc (1/1)",
		"[01/02]  {{opaque}} Release Info.sfv yEnc (1/1)",
		"[01/02]  &#9;Release Info.nfo yEnc (1/1)",
		"[01/02] movie.mkv Release Info.par2 yEnc (1/1)",
		"[01/02] movie.zip Release Info.nfo yEnc (1/1)",
		"[01/02] ../Release Info.nfo yEnc (1/1)",
		"[01/02] {{opaque}} Release Info.sfv yEnc (1/1)",
		"[01/02] ../Release Info.nfo yEnc (1/1) ",
		"[01/02] movie.mkv Release Info.par2 yEnc (1/1) ",
		"[01/02] Release Info.par2 yEnc (1/1) other.mkv",
		"[01/02] Release Info.par2 yEnc (1/1) other.nfo",
		"[01/02] Release Info.par2 yEnc (1/1) other.bin",
		"[01/02] Release Info.par2 yEnc (1/1) ../other",
		"[01/02] Release Info.par2 yEnc (1/1) 1/2",
		"[01/02] movie.mkv yEnc (1/1) ",
		"[01/02] movie.mkv yEnc (1/1) 42 bytes",
	} {
		nzb := strings.Replace(videoNZB, "sample.mkv", subject, 1)
		if _, err := lib.Add(t.Context(), []byte(nzb)); RejectionReason(err) != reasonNZBSubject {
			t.Errorf("unsafe subject %q: %v", subject, err)
		}
	}
	if len(source.calls) != 0 || len(source.checks) != 0 || len(lib.List()) != 0 {
		t.Fatal("ambiguous input reached provider or catalog")
	}
	for _, name := range []string{
		"Title.1900.mkv", "Title.1999.1080p.mkv", "Title.2000.mp4", "Title.2099.HD.mkv",
		"Title.x264.mp4", "Title.2025.x265.mkv", "Title.X264.1999.1080p.mkv", "Title.2025.X265.1080p.mkv",
	} {
		if got, err := postedName("[01/02] " + name + " yEnc (1/3)"); err != nil || got != name {
			t.Errorf("dotted label in %q: %q, %v", name, got, err)
		}
	}
}
