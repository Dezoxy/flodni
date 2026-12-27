package usenet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	taggedArchiveStride = 768
	taggedArchiveSplit1 = 1900
	taggedArchiveSplit2 = 3611
	taggedArchiveSize   = 4984
)

func taggedArchiveVideo(extension string) []byte {
	source, _ := directTaggedFixture(extension)
	head := source.articles["head@test"].Data
	video := make([]byte, taggedArchiveSize)
	if extension == ".mkv" {
		copy(video, head)
		return video
	}
	// Put moov entirely in the final article and skip unread mdat bytes.
	ftypSize := int(binary.BigEndian.Uint32(head))
	movie := head[ftypSize : len(head)-8]
	copy(video, head[:ftypSize])
	binary.BigEndian.PutUint32(video[ftypSize:], uint32(len(video)-len(movie)-ftypSize))
	copy(video[ftypSize+4:], "mdat")
	copy(video[len(video)-len(movie):], movie)
	return video
}

func rar5TaggedFixtureVolumes(name string, video []byte, fault string) [][]byte {
	return rar5FixtureVolumes(name, video, fault, taggedArchiveSplit1, taggedArchiveSplit2)
}

func rar5FixtureVolumes(name string, video []byte, fault string, split ...int) [][]byte {
	split = append([]int{0}, split...)
	split = append(split, len(video))
	var volumes [][]byte
	for i := range len(split) - 1 {
		part := video[split[i]:split[i+1]]
		main, file, end := []byte{1, 0, 1}, []byte{2, 2}, []byte{5, 0, 0}
		if i > 0 {
			main = []byte{1, 0, 3, byte(i)}
			file[1] |= 8
		}
		if i < len(split)-2 {
			file[1] |= 16
			end[2] = 1
		}
		if i == 0 && fault == "header encryption" {
			main[0] = 4
		}
		if i == 0 && fault == "member encryption" {
			file[1] |= 1
			file = append(file, 2) // length of the extra record
		}
		file = binary.AppendUvarint(file, uint64(len(part)))
		file = append(file, 0)
		file = binary.AppendUvarint(file, uint64(len(video)))
		file = append(file, 0) // attributes
		compression := uint64(0)
		if i == 0 && fault == "compressed" {
			compression = 0x80 // first compression method bit
		}
		file = binary.AppendUvarint(file, compression)
		file = append(file, 0, byte(len(name)))
		file = append(file, name...)
		if i == 0 && fault == "member encryption" {
			file = append(file, 1, 1)
		}
		volumes = append(volumes, rar5TestVolume(main, file, part, end).Data)
	}
	return volumes
}

func taggedArchiveVolumes(version int, extension string, video []byte) [][]byte {
	name := "fixture" + extension
	if version == 4 {
		return rar4FixtureVolumes(name, video, taggedArchiveSplit1, taggedArchiveSplit2)
	}
	return rar5TaggedFixtureVolumes(name, video, "")
}

func assertTaggedArchiveChecks(t *testing.T, source *stubSource) {
	t.Helper()
	if len(source.calls) != 6 || !slices.Equal(source.calls[:2], []string{"1-1@test", "1-3@test"}) {
		t.Fatalf("first volume must complete before further probes: %v", source.calls)
	}
	if got := slices.Sorted(slices.Values(source.calls[2:])); !slices.Equal(got, []string{"2-1@test", "2-3@test", "3-1@test", "3-2@test"}) {
		t.Fatalf("expected only the verified boundaries, got %v", got)
	}
	wantIDs := []string{"1-1@test", "1-2@test", "1-3@test", "2-1@test", "2-2@test", "2-3@test", "3-1@test", "3-2@test"}
	if len(source.checks) != 1 || !slices.Equal(source.checks[0], wantIDs) {
		t.Fatalf("expected all selected articles and no sidecars, got %v", source.checks)
	}
}

func TestPasswordTaggedArchiveUsesSameManifest(t *testing.T) {
	for _, version := range []int{4, 5} {
		for _, extension := range []string{".mkv", ".mp4"} {
			t.Run(fmt.Sprintf("RAR%d%s", version, extension), func(t *testing.T) {
				video := taggedArchiveVideo(extension)
				source, nzb := fixtureVolumeNZBWithStride(taggedArchiveVolumes(version, extension, video), taggedArchiveStride)
				dir := t.TempDir()
				lib, err := Open(dir, source)
				if err != nil {
					t.Fatal(err)
				}
				tagged := passwordTagged(taggedExtraFile(string(nzb), "fixture.vol00+01.par2"))
				tagged = addTaggedSidecar(tagged, "fixture.SfV", "sfv@test")
				tagged = addTaggedSidecar(tagged, "fixture.NFO", "nfo@test")
				r, err := lib.Add(t.Context(), []byte(tagged))
				if err != nil || len(r.Files) != 1 || r.Files[0].Name != "fixture"+extension || r.Files[0].Size != int64(len(video)) {
					t.Fatalf("archive admission: %+v, %v", r, err)
				}
				assertTaggedArchiveChecks(t, source)
				source.calls, source.checks = nil, nil
				restarted, err := Open(dir, source)
				if err != nil || restarted.Get(r.ID) == nil || len(source.calls) != 0 || len(source.checks) != 0 {
					t.Fatalf("restart should load the manifest without provider calls: %v", err)
				}
				for _, input := range []string{strings.Replace(tagged, ignoredPassword, "another-synthetic-value", 1), string(nzb)} {
					again, err := restarted.Add(t.Context(), []byte(input))
					if err != nil || again.ID != r.ID || len(restarted.List()) != 1 {
						t.Fatalf("identity changed on retry: %v", err)
					}
					assertTaggedArchiveChecks(t, source)
					source.calls, source.checks = nil, nil
				}
				manifest, err := os.ReadFile(filepath.Join(dir, r.ID+".json"))
				if err != nil {
					t.Fatal(err)
				}
				for _, absent := range []string{ignoredPassword, "another-synthetic-value", "sidecar@test", "sfv@test", "nfo@test", "verifyPlain", "password"} {
					if bytes.Contains(manifest, []byte(absent)) {
						t.Fatal("admission retained metadata outside the selected archive")
					}
				}
				off := taggedArchiveSplit1 - 7
				buf := make([]byte, 17)
				n, err := restarted.ReadAt(t.Context(), restarted.Get(r.ID).Files[0], buf, int64(off))
				if n != len(buf) || err != nil || !bytes.Equal(buf, video[off:off+n]) ||
					!slices.Equal(source.calls, []string{"1-3@test", "2-1@test"}) {
					t.Fatalf("unaligned read across member spans: %d bytes, %v, %v", n, err, source.calls)
				}
			})
		}
	}
}

func TestPasswordTaggedArchiveRejectsInvalidNZBBeforeFetch(t *testing.T) {
	for _, names := range [][]string{
		{"a.rar"}, {"a.rar", "a.r01"}, {"a.part1.rar", "b.part2.rar"}, {"a.part1.rar", "a.part01.rar"},
		{"a.rar", "a.r00", "trailer.mp4"}, {"a.rar", "a.r00", "sample.mkv"}, {"a.rar", "a.r00", "a.zip"},
		{"a.rar", "a.r00", "unknown.bin"}, {"a.rar", "a.r00", "../unsafe.par2"},
		{"a.rar", "a.r00", "../unsafe.sfv"}, {"a.rar", "a.r00", "../unsafe.nfo"},
		{"a.rar", "a.r00", "a.sfv", "b.SFV"}, {"a.rar", "a.r00", "a.nfo", "b.NFO"},
	} {
		t.Run(strings.Join(names, ","), func(t *testing.T) {
			source := &stubSource{}
			nzb := passwordTagged(string(namedVolumesNZB(names...)))
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := lib.Add(t.Context(), []byte(nzb)); got != nil || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("ambiguous tagged archive accepted: %v", err)
			}
			if len(source.calls) != 0 || len(source.checks) != 0 || len(lib.List()) != 0 {
				t.Fatal("invalid archive reached the provider")
			}
		})
	}
}

func TestPasswordTaggedArchiveRejectsUncheckedPayloads(t *testing.T) {
	for _, version := range []int{4, 5} {
		for _, tc := range []struct {
			fault, extension string
			wantErr          error
			wantCalls        int
		}{
			{"header encryption", ".mkv", ErrUnsupported, 2},
			{"member encryption", ".mkv", ErrUnsupported, 2},
			{"compressed", ".mkv", ErrUnsupported, 2},
			{"corrupt header", ".mkv", ErrUnsupported, 2},
			{"extra member", ".mkv", ErrUnsupported, 2},
			{"protected tracks", ".mkv", ErrUnsupported, 2},
			{"metadata gap", ".mkv", ErrUnsupported, 2},
			{"protected tracks", ".mp4", ErrUnsupported, 6},
			{"metadata gap", ".mp4", ErrUnsupported, 6},
			{"missing first tail", ".mp4", io.ErrUnexpectedEOF, 2},
			{"missing final tail", ".mp4", io.ErrUnexpectedEOF, -1},
			{"wrong final tail geometry", ".mp4", ErrUnsupported, -1},
			{"mixed RAR versions", ".mkv", ErrUnsupported, -1},
		} {
			t.Run(fmt.Sprintf("RAR%d%s/%s", version, tc.extension, tc.fault), func(t *testing.T) {
				video := taggedArchiveVideo(tc.extension)
				switch tc.fault {
				case "protected tracks":
					if tc.extension == ".mkv" {
						copy(video[bytes.Index(video, []byte("\x86\x87V_CODEC")):], "\x6d\x80\x86\x62\x40\x83\x50\x35\x80")
					} else {
						copy(video[bytes.Index(video, []byte("avc1")):], "encv")
					}
				case "metadata gap":
					moveTaggedArchiveMetadataIntoGap(video, tc.extension)
				}
				volumes := taggedArchiveVolumes(version, tc.extension, video)
				switch tc.fault {
				case "header encryption", "member encryption", "compressed":
					if version == 4 {
						setRAR4TaggedFixtureFault(volumes[0], tc.fault)
					} else {
						volumes = rar5TaggedFixtureVolumes("fixture"+tc.extension, video, tc.fault)
					}
				case "corrupt header":
					volumes[0][9] ^= 1
				case "extra member":
					footer := 9
					header := rar4FixtureVolumes("other.mkv", video, taggedArchiveSplit1, taggedArchiveSplit2)[0][20:61]
					if version == 5 {
						footer = 8
						header = rar5TestBlock(2, 0)
					}
					at := len(volumes[0]) - footer
					volumes[0] = slices.Concat(volumes[0][:at], header, volumes[0][at:])
				case "mixed RAR versions":
					volumes[1] = taggedArchiveVolumes(9-version, tc.extension, video)[1]
				}
				source, nzb := fixtureVolumeNZBWithStride(volumes, taggedArchiveStride)
				switch tc.fault {
				case "missing first tail":
					delete(source.articles, "1-3@test")
				case "missing final tail":
					delete(source.articles, "3-2@test")
				case "wrong final tail geometry":
					tail := source.articles["3-2@test"]
					tail.Begin--
					source.articles["3-2@test"] = tail
				}
				assertTaggedArchiveRejected(t, source, passwordTagged(string(nzb)), tc.wantErr, tc.wantCalls)
			})
		}
	}
}

func moveTaggedArchiveMetadataIntoGap(video []byte, extension string) {
	if extension == ".mkv" {
		tracks := bytes.Index(video, []byte("\x16\x54\xae\x6b"))
		const padding = taggedArchiveStride
		copy(video[tracks+3+padding:], video[tracks:])
		copy(video[tracks:], []byte{0xec, 0x43, 0x00}) // a Void element with a 768-byte payload
		clear(video[tracks+3 : tracks+3+padding])
		return
	}
	ftypSize := int(binary.BigEndian.Uint32(video))
	movieAt := ftypSize + int(binary.BigEndian.Uint32(video[ftypSize:]))
	const gap = taggedArchiveStride + 32
	movie := bytes.Clone(video[movieAt:])
	copy(video[gap:], movie)
	binary.BigEndian.PutUint32(video[ftypSize:], gap-uint32(ftypSize))
	freeAt := gap + len(movie)
	binary.BigEndian.PutUint32(video[freeAt:], uint32(len(video)-freeAt))
	copy(video[freeAt+4:], "free")
}

func setRAR4TaggedFixtureFault(volume []byte, fault string) {
	const magicLength, mainEnd = 7, 20
	main := volume[magicLength:mainEnd]
	file := volume[mainEnd:]
	le := binary.LittleEndian
	file = file[:le.Uint16(file[5:])]
	switch fault {
	case "header encryption":
		main[3] |= 0x80
	case "member encryption":
		file[3] |= 4
	case "compressed":
		file[25] = 0x31
	}
	le.PutUint16(main, uint16(crc32.ChecksumIEEE(main[2:])))
	le.PutUint16(file, uint16(crc32.ChecksumIEEE(file[2:])))
}

func assertTaggedArchiveRejected(t *testing.T, source *stubSource, nzb string, wantErr error, wantCalls int) {
	t.Helper()
	dir := t.TempDir()
	lib, err := Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	got, err := lib.Add(t.Context(), []byte(nzb))
	if got != nil || !errors.Is(err, wantErr) || strings.Contains(err.Error(), ignoredPassword) || len(lib.List()) != 0 {
		t.Fatalf("invalid tagged archive was not rejected safely: %v", err)
	}
	if wantCalls >= 0 && len(source.calls) != wantCalls || len(source.checks) != 0 {
		t.Fatalf("wrong provider calls: %v, STAT %v", source.calls, source.checks)
	}
	for _, call := range source.calls {
		if !slices.Contains([]string{"1-1@test", "1-3@test", "2-1@test", "2-3@test", "3-1@test", "3-2@test"}, call) {
			t.Fatalf("requested unverified interior or sidecar article: %q", call)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected catalog entries: %v, %v", entries, err)
	}
}

func TestPasswordTaggedArchiveRejectsMalformedAndDuplicateTags(t *testing.T) {
	nzb := passwordTagged(string(namedVolumesNZB("a.rar", "a.r00")))
	for _, tc := range []struct {
		name, input string
		want        error
	}{
		{"duplicate", strings.Replace(nzb, "</head>", `<meta type=" PASSWORD ">ignored</meta></head>`, 1), ErrUnsupported},
		{"misplaced", strings.Replace(nzb, "<head>", "", 1), ErrInvalidNZB},
		{"invalid attribute", strings.Replace(nzb, `type="password"`, `type="password" type="title"`, 1), ErrInvalidNZB},
		{"invalid child", strings.Replace(nzb, ignoredPassword, "<value>"+ignoredPassword+"</value>", 1), ErrInvalidNZB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &stubSource{}
			assertTaggedArchiveRejected(t, source, tc.input, tc.want, 0)
		})
	}
}

func TestPasswordTaggedArchiveAcceptsFrontMP4MetadataWithFooterOnlyTail(t *testing.T) {
	for _, version := range []int{4, 5} {
		t.Run(fmt.Sprintf("RAR%d", version), func(t *testing.T) {
			full := taggedArchiveVolumes(version, ".mp4", taggedArchiveVideo(".mp4"))
			last := Article{Data: full[2], Size: int64(len(full[2]))}
			member, err := parseRARVolume(last, last, 2, 3)
			if err != nil {
				t.Fatal(err)
			}
			// Align the movie's end to the end of the last volume's first
			// article, leaving its final article with archive framing only.
			video := make([]byte, taggedArchiveSplit2+taggedArchiveStride-int(member.offset))
			head := directMP4Metadata("avc1", true)
			copy(video, head)
			mdatAt := len(head) - 8
			binary.BigEndian.PutUint32(video[mdatAt:], uint32(len(video)-mdatAt))
			source, nzb := fixtureVolumeNZBWithStride(taggedArchiveVolumes(version, ".mp4", video), taggedArchiveStride)
			first, tail := source.articles["3-1@test"], source.articles["3-2@test"]
			member, err = parseRARVolume(first, tail, 2, 3)
			if err != nil || tail.Begin != member.offset+member.length {
				t.Fatalf("fixture tail must begin past the MP4 bytes: %+v, %v", member, err)
			}
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			if release, err := lib.Add(t.Context(), []byte(passwordTagged(string(nzb)))); err != nil || release == nil {
				t.Fatalf("admission with complete metadata in the head: %v", err)
			}
			assertTaggedArchiveChecks(t, source)
		})
	}
}
