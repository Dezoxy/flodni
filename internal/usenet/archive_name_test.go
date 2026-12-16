package usenet

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestArchiveVideoName(t *testing.T) {
	for _, path := range []string{"Release/clip.mkv", `Release\Disc 1\clip.mkv`, "clip.mkv"} {
		if got, err := archiveVideoName(path); err != nil || got != "clip.mkv" {
			t.Fatalf("%q: got %q, %v", path, got, err)
		}
	}
	for _, path := range []string{
		"/Release/clip.mkv", `\Release\clip.mkv`, `C:\Release\clip.mkv`,
		`\\host\share\clip.mkv`, "Release/../clip.mkv", "Release/./clip.mkv",
		"Release//clip.mkv", "Release/.hidden/clip.mkv", "Release/ clip.mkv",
		"Release/clip.mkv/", "Release/sample.mkv", "Release/Sample/clip.mkv", "Release/clip.avi", "Release:alt/clip.mkv",
		"Release/clip\x00.mkv", "Release/\xff.mkv", strings.Repeat("x", 255) + "/clip.mkv",
	} {
		if _, err := archiveVideoName(path); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: got %v", path, err)
		}
	}
}

func nestedRAR5Fixture(names [3]string, video []byte) [][]byte {
	volumes := make([][]byte, len(names))
	for i, name := range names {
		main := []byte{1, 0, 3, byte(i)}
		if i == 0 {
			main = []byte{1, 0, 1}
		}
		flags, more := byte(2), byte(0)
		if i > 0 {
			flags |= 8
		}
		if i < len(names)-1 {
			flags |= 16
			more = 1
		}
		header := []byte{2, flags, 8, 0, 24, 0, 0, 0, byte(len(name))}
		header = append(header, name...)
		volumes[i] = rar5TestVolume(main, header, video[i*8:(i+1)*8], []byte{5, 4, more}).Data
	}
	return volumes
}

func TestNestedStoredArchiveRoundTrip(t *testing.T) {
	video := []byte("\x1a\x45\xdf\xa3abcdefghijklmnopqrst")
	for _, fixture := range []struct {
		version string
		build   func([3]string) [][]byte
	}{
		{"RAR4", func(names [3]string) [][]byte {
			return [][]byte{
				rar4FixtureVolumes(names[0], video, 8, 16)[0],
				rar4FixtureVolumes(names[1], video, 8, 16)[1],
				rar4FixtureVolumes(names[2], video, 8, 16)[2],
			}
		}},
		{"RAR5", func(names [3]string) [][]byte { return nestedRAR5Fixture(names, video) }},
	} {
		t.Run(fixture.version, func(t *testing.T) {
			const nested = `Release\Disc 1\clip.mkv`
			volumes := fixture.build([3]string{nested, nested, nested})
			source, nzb := fixtureVolumeNZB(volumes)
			dir := t.TempDir()
			library, err := Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			release, err := library.Add(t.Context(), nzb)
			if err != nil || len(release.Files) != 1 || release.Files[0].Name != "clip.mkv" {
				t.Fatalf("add %+v: %v", release, err)
			}
			source.calls = nil
			library, err = Open(dir, source)
			if err != nil || len(source.calls) != 0 {
				t.Fatalf("reopen: %v with %d provider calls", err, len(source.calls))
			}
			reopened := library.Get(release.ID)
			if reopened == nil || len(reopened.Files) != 1 || reopened.Files[0].Name != "clip.mkv" {
				t.Fatalf("reopened release %+v", reopened)
			}
			for _, offset := range []int{14, 6, 20, 1} {
				got := make([]byte, 4)
				n, err := library.ReadAt(t.Context(), reopened.Files[0], got, int64(offset))
				if err != nil || n != len(got) || !bytes.Equal(got, video[offset:offset+4]) {
					t.Fatalf("ReadAt(%d) = %d, %q, %v", offset, n, got, err)
				}
			}
			for _, mismatched := range []string{
				`Different\Disc 1\clip.mkv`, "Release/Disc 1/clip.mkv", "release/../clip.mkv", "Sample/clip.mkv",
			} {
				source, nzb := fixtureVolumeNZB(fixture.build([3]string{nested, mismatched, nested}))
				library, err := Open(t.TempDir(), source)
				if err != nil {
					t.Fatal(err)
				}
				if release, err := library.Add(t.Context(), nzb); release != nil || !errors.Is(err, ErrUnsupported) {
					t.Fatalf("mismatched path %q: %+v, %v", mismatched, release, err)
				}
			}
		})
	}
}
