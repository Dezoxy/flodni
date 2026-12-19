package usenet

import (
	"errors"
	"fmt"
	"testing"
)

func checkDetail(t *testing.T, err error, reason Reason, detail string) {
	t.Helper()
	if !errors.Is(err, ErrUnsupported) || RejectionReason(err) != reason || RejectionDetail(err) != detail {
		t.Fatalf("got %v with %q/%q, want unsupported with %q/%q", err, RejectionReason(err), RejectionDetail(err), reason, detail)
	}
}

func TestNoVideoDetailsBeforeFetch(t *testing.T) {
	s := articleFixture()
	lib, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		names  []string
		detail string
	}{
		{[]string{"sample.MKV", "clip-sample.mp4"}, "samples_only"},
		{[]string{"clip.NFO", "clip.sfv", "clip.vol001.par2"}, "sidecars_only"},
		{[]string{"clip.avi", "sample.mkv", "clip.nfo"}, "unknown_suffix"},
		{[]string{"clip.nfo", "sample.mp4"}, "samples_only"},
		{[]string{"clip.avi", "opaque"}, "opaque_or_ambiguous"},
		{[]string{"opaque", "clip.avi"}, "opaque_or_ambiguous"},
		{[]string{"clip.mkv (1/3)"}, "opaque_or_ambiguous"},
		{[]string{"../clip.nfo"}, "opaque_or_ambiguous"},
	} {
		t.Run(tc.detail, func(t *testing.T) {
			_, err := lib.Add(t.Context(), namedVolumesNZB(tc.names...))
			checkDetail(t, err, reasonNZBNoVideo, tc.detail)
		})
	}
	if len(s.calls) != 0 || len(s.checks) != 0 || len(lib.List()) != 0 {
		t.Fatal("no-video rejection reached provider or catalog")
	}
}

func TestRARHeaderDetails(t *testing.T) {
	first, last := rar4Articles(0)
	for _, tc := range []struct {
		head   []byte
		detail string
	}{
		{[]byte("not RAR"), "signature"},
		{first.Data[:4], "truncated"},
		{first.Data[:9], "truncated"},
		{first.Data[:19], "truncated"},
		{[]byte("Rar!\x1a\x07\x01"), "truncated"},
		{[]byte("Rar!\x1a\x07\x01\x00\x00"), "truncated"},
		{[]byte("Rar!\x1a\x07\x01\x00\x00\x00\x00\x00\x80"), "truncated"},
		{[]byte("Rar!\x1a\x07\x01\x00\x00\x00\x00\x00\x08\x01"), "truncated"},
	} {
		head := first
		head.Data = tc.head
		_, err := parseRARVolume(head, last, 0, 3)
		checkDetail(t, err, reasonArchiveHeader, tc.detail)
	}

	for _, tc := range []struct {
		flags  byte
		detail string
	}{
		{0x11, "checksum"},
		{0x19, "unsupported_flags"},
		{0x10, "unsupported_flags"},
	} {
		head, tail := rar4Articles(0)
		header := head.Data[7:20]
		header[3] = tc.flags
		sealRAR4Header(header)
		if tc.detail == "checksum" {
			header[0] ^= 1
		}
		_, err := parseRARVolume(head, tail, 0, 3)
		checkDetail(t, err, reasonArchiveHeader, tc.detail)
	}
	_, err := parseRARVolume(first, last, 1, 3)
	checkDetail(t, err, reasonArchiveHeader, "volume_mismatch")
	first.Data[14] = 1 // Reserved field with valid checksum, no known detail.
	sealRAR4Header(first.Data[7:20])
	_, err = parseRARVolume(first, last, 0, 3)
	checkDetail(t, err, reasonArchiveHeader, "")

	for _, tc := range []struct {
		main   []byte
		index  int
		detail string
	}{
		{[]byte{1, 0, 1}, 0, "checksum"},
		{[]byte{1, 2, 1}, 0, "unsupported_flags"},
		{[]byte{1, 0, 5}, 0, "unsupported_flags"},
		{[]byte{1, 0, 0}, 0, "unsupported_flags"},
		{[]byte{1, 0, 3, 1}, 0, "volume_mismatch"},
		{[]byte{1, 0, 1}, 1, "volume_mismatch"},
		{[]byte{1, 0, 3, 2}, 1, "volume_mismatch"},
		{[]byte{1, 0, 3}, 1, "truncated"},
		{[]byte{1, 0, 1, 1}, 0, ""},
	} {
		a := rar5TestVolume(tc.main, nil, nil, nil)
		if tc.detail == "checksum" {
			a.Data[8] ^= 1
		}
		_, err := parseRARVolume(a, a, tc.index, 3)
		checkDetail(t, err, reasonArchiveHeader, tc.detail)
	}
}

func TestRejectionDetailAllowlist(t *testing.T) {
	for _, tc := range []struct {
		reason Reason
		detail rejectionDetail
	}{
		{reasonNZBNoVideo, "signature"},
		{reasonArchiveHeader, "samples_only"},
		{reasonArchiveHeader, "untrusted"},
		{reasonArticleMissing, "checksum"},
		{reasonArticleInvalid, "truncated"},
		{reasonArticleUnconfirmed, "signature"},
	} {
		err := rejection{reason: tc.reason, detail: tc.detail, cause: ErrUnsupported}
		checkDetail(t, fmt.Errorf("wrapped: %w", err), tc.reason, "")
	}
}
