package mkvfilter

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
)

func testMP4Box(kind string, content ...[]byte) []byte {
	payload := bytes.Join(content, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(payload)+8)), kind...), payload...)
}

func testMP4FileType() []byte {
	return testMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41mp42"))
}

func testMP4Track(id uint32, handler, codec string, extras ...[]byte) []byte {
	return testMP4TrackWithTables(id, handler, codec, nil, nil, extras...)
}

func testMP4TrackWithTables(id uint32, handler, codec string, sizes, fonts []byte, extras ...[]byte) []byte {
	if sizes == nil {
		sizes = []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1}
	}
	tkhd, hdlr := make([]byte, 84), make([]byte, 24)
	tkhd[3] = 3
	binary.BigEndian.PutUint32(tkhd[12:], id)
	copy(hdlr[8:], handler)
	sample := make([]byte, 8)
	sample[7] = 1 // the first data reference
	switch codec {
	case "avc1":
		sample = append(sample, make([]byte, 70)...)
	case "ec-3":
		sample = append(sample, make([]byte, 20)...)
	case "tx3g":
		sample = append(sample, make([]byte, 30)...)
		if fonts == nil {
			fonts = []byte{0, 1, 0, 1, 3, 'S', 'a', 'n'}
		}
		sample = append(sample, testMP4Box("ftab", fonts)...)
	}
	count := []byte{0, 0, 0, 0, 0, 0, 0, 1}
	dref := testMP4Box("dref", count, testMP4Box("url ", []byte{0, 0, 0, 1}))
	stbl := testMP4Box("stbl",
		testMP4Box("stsd", count, testMP4Box(codec, sample)),
		testMP4Box("stts", count, make([]byte, 8)),
		testMP4Box("stsc", count, make([]byte, 12)),
		testMP4Box("stsz", sizes),
		testMP4Box("stco", count, []byte{0, 0, 0, 48}))
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], 1000)
	media := testMP4Box("mdia", testMP4Box("mdhd", mdhd), testMP4Box("hdlr", hdlr),
		testMP4Box("minf", testMP4Box("nmhd", make([]byte, 4)), testMP4Box("dinf", dref), stbl))
	return testMP4Box("trak", append([][]byte{testMP4Box("tkhd", tkhd), media}, extras...)...)
}

type testMP4Region struct {
	start int64
	data  []byte
}

type testSparseMP4 struct {
	regions     []testMP4Region
	noReadFrom  int64
	noReadTo    int64
	reads, read int
}

func (r *testSparseMP4) ReadAt(buf []byte, off int64) (int, error) {
	r.reads++
	r.read += len(buf)
	if r.noReadTo != 0 && off < r.noReadTo && off+int64(len(buf)) > r.noReadFrom {
		return 0, fmt.Errorf("sample size data read at %d (%d bytes)", off, len(buf))
	}
	for _, region := range r.regions {
		if start := off - region.start; start >= 0 && start <= int64(len(region.data))-int64(len(buf)) {
			return copy(buf, region.data[start:]), nil
		}
	}
	return 0, fmt.Errorf("unexpected sparse read at %d (%d bytes)", off, len(buf))
}

func TestMP4PlanSkipsSparseMediaAndEditsOnlyTimedText(t *testing.T) {
	ftyp := testMP4FileType() // 36 bytes, as in a conventional fast-start or tail-indexed MP4.
	const freeSize = 7<<20 + 128
	const mediaSize = 8<<30 + 12345
	prefix := append(binary.BigEndian.AppendUint32(bytes.Clone(ftyp), freeSize), "free"...)
	media := binary.BigEndian.AppendUint64([]byte{0, 0, 0, 1, 'm', 'd', 'a', 't'}, mediaSize)
	mediaStart := int64(len(ftyp)) + freeSize
	movieStart := mediaStart + mediaSize
	movieHeader := testMP4MovieHeader()
	const sizeArray = 7 << 20
	sizes := make([]byte, 12+sizeArray)
	binary.BigEndian.PutUint32(sizes[8:], sizeArray/4)
	video := testMP4TrackWithTables(1, "vide", "avc1", sizes, nil)
	audio := testMP4Track(2, "soun", "ec-3")
	subtitle1, subtitle2 := testMP4Track(3, "sbtl", "tx3g"), testMP4Track(4, "sbtl", "tx3g")
	movie := testMP4Box("moov", movieHeader, video, audio, subtitle1, subtitle2)
	sizeData := movieStart + int64(bytes.Index(movie, []byte("stsz"))) + 4 + 12
	reader := &testSparseMP4{
		regions:    []testMP4Region{{0, prefix}, {mediaStart, media}, {movieStart, movie}},
		noReadFrom: sizeData, noReadTo: sizeData + sizeArray,
	}
	plan, err := PlanWithOptions(reader, movieStart+int64(len(movie)), PlanOptions{
		OnExtendedScan: func() { t.Error("MP4 triggered the extended Matroska walk") },
	})
	if err != nil || plan == nil {
		t.Fatalf("tail-indexed MP4 plan = %v, %v", plan, err)
	}

	firstTrack := 8 + len(movieHeader) + len(video) + len(audio)
	want := bytes.Clone(movie)
	for _, offset := range []int{firstTrack + 4, firstTrack + len(subtitle1) + 4} {
		copy(want[offset:], "free")
		for lo := offset - 1; lo <= offset+4; lo++ {
			hi := lo + 1
			got := bytes.Clone(movie[lo:hi])
			plan.Apply(got, movieStart+int64(lo))
			if !bytes.Equal(got, want[lo:hi]) {
				t.Fatalf("one-byte overlay at %d = %q, want %q", lo, got, want[lo:hi])
			}
		}
	}
	got := bytes.Clone(movie)
	plan.Apply(got, movieStart)
	if !bytes.Equal(got, want) {
		t.Fatal("only the two timed-text track types may change")
	}
	if reader.reads > 160 || reader.read > 4096 {
		t.Fatalf("planner read %d ranges and %d bytes for a sparse MP4", reader.reads, reader.read)
	}
}

func testMP4MovieHeader() []byte {
	header := make([]byte, 100)
	binary.BigEndian.PutUint32(header[12:], 1000)
	return testMP4Box("mvhd", header)
}

func testMP4Document(tracks ...[]byte) []byte {
	movie := testMP4Box("moov", append([][]byte{testMP4MovieHeader()}, tracks...)...)
	return bytes.Join([][]byte{testMP4FileType(), testMP4Box("mdat", make([]byte, 24)), movie}, nil)
}

func TestMP4PlanKeepsChaptersAndNonTargetTracks(t *testing.T) {
	chapterIDs := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 2), 3)
	video := testMP4Track(1, "vide", "avc1", testMP4Box("tref", testMP4Box("chap", chapterIDs)))
	chapters := testMP4Track(2, "text", "text")
	referenced := testMP4Track(3, "sbtl", "tx3g")
	otherText := testMP4Track(4, "meta", "mett")
	subtitle := testMP4Track(5, "sbtl", "tx3g")
	// The type remains four bytes from the start when the track uses a large size.
	large := binary.BigEndian.AppendUint64([]byte{0, 0, 0, 1, 't', 'r', 'a', 'k'}, uint64(len(subtitle)+8))
	subtitle = append(large, subtitle[8:]...)
	input := testMP4Document(video, chapters, referenced, otherText, subtitle)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	want := bytes.Clone(input)
	copy(want[len(want)-len(subtitle)+4:], "free")
	got := bytes.Clone(input)
	p.Apply(got, 0)
	if !bytes.Equal(got, want) {
		t.Fatal("only the unreferenced timed-text track should change")
	}
}

func testMP4Chapter(id uint32) []byte {
	return testMP4Box("tref", testMP4Box("chap", binary.BigEndian.AppendUint32(nil, id)))
}

func TestMP4PlanNoOpForOtherContainerOrTrackTypes(t *testing.T) {
	for name, input := range map[string][]byte{
		"other container":          []byte("this container is not MP4"),
		"short prefix":             []byte{0, 0, 0, 8, 'f', 't', 'y'},
		"image brands":             testMP4Box("ftyp", []byte("avif\x00\x00\x00\x00avifmif1")),
		"QuickTime":                testMP4Box("ftyp", []byte("qt  \x00\x00\x00\x00qt  ")),
		"valid without timed text": testMP4Document(testMP4Track(1, "soun", "ec-3"), testMP4Track(2, "meta", "mett")),
		"valid with chapters only": testMP4Document(testMP4Track(1, "soun", "ec-3", testMP4Chapter(2)), testMP4Track(2, "text", "text")),
	} {
		t.Run(name, func(t *testing.T) {
			if p, err := Plan(bytes.NewReader(input), int64(len(input))); p != nil || err != nil {
				t.Fatalf("Plan = %v, %v; want a no-op", p, err)
			}
		})
	}
}

func TestMP4PlanDeclinesUnsafeShapesWithoutPartialEdits(t *testing.T) {
	text := testMP4Track(1, "sbtl", "tx3g")
	audio := testMP4Track(2, "soun", "ec-3")
	replace := func(from []byte, old, updated string) []byte {
		want := bytes.Replace(from, []byte(old), []byte(updated), 1)
		if len(want) != len(from) || bytes.Equal(from, want) {
			t.Fatalf("invalid fixture replacement %q with %q", old, updated)
		}
		return want
	}
	badAt := func(input []byte, key string, offset int, value byte) []byte {
		got := bytes.Clone(input)
		off := bytes.Index(got, []byte(key))
		if off < 0 {
			t.Fatalf("missing fixture marker %q", key)
		}
		got[off+offset] = value
		return got
	}
	valid := testMP4Document(text, audio)
	tests := map[string][]byte{
		"late fragment":           bytes.Join([][]byte{valid, testMP4Box("moof")}, nil),
		"fragmented movie":        testMP4Document(text, testMP4Box("mvex")),
		"compressed movie":        testMP4Document(text, testMP4Box("cmov")),
		"late protection box":     bytes.Join([][]byte{valid, testMP4Box("pssh")}, nil),
		"protected audio":         testMP4Document(text, testMP4Track(2, "soun", "enca")),
		"external audio":          testMP4Document(text, replace(audio, "url \x00\x00\x00\x01", "url \x00\x00\x00\x00")),
		"mismatched entries":      testMP4Document(text, badAt(audio, "stsd", 11, 2)),
		"bad data reference":      testMP4Document(text, badAt(audio, "ec-3", 11, 2)),
		"duplicate track":         testMP4Document(text, testMP4Track(1, "vide", "avc1")),
		"zero track ID":           testMP4Document(text, testMP4Track(0, "vide", "avc1")),
		"missing media header":    testMP4Document(text, replace(audio, "mdhd", "free")),
		"duplicate track header":  testMP4Document(text, testMP4Track(2, "soun", "ec-3", testMP4Box("tkhd", make([]byte, 84)))),
		"unsupported header ver":  testMP4Document(text, badAt(audio, "mdhd", 4, 2)),
		"missing referenced ID":   testMP4Document(text, testMP4Track(2, "soun", "ec-3", testMP4Chapter(9))),
		"ambiguous text type":     testMP4Document(text, testMP4Track(2, "text", "tx3g")),
		"unreferenced text":       testMP4Document(text, testMP4Track(2, "text", "text")),
		"standalone WebVTT":       testMP4Document(testMP4Track(2, "subt", "wvtt")),
		"mixed WebVTT":            testMP4Document(text, testMP4Track(2, "subt", "wvtt")),
		"mixed TTML":              testMP4Document(text, testMP4Track(2, "subt", "stpp")),
		"mixed captions":          testMP4Document(text, testMP4Track(2, "clcp", "c608")),
		"nonchapter reference":    testMP4Document(text, testMP4Track(2, "vide", "avc1", testMP4Box("tref", testMP4Box("hint", []byte{0, 0, 0, 1})))),
		"misleading video header": testMP4Document(text, replace(testMP4Track(2, "sbtl", "tx3g"), "nmhd", "vmhd")),
		"missing font table":      testMP4Document(text, replace(testMP4Track(2, "sbtl", "tx3g"), "ftab", "free")),
		"malformed font table":    testMP4Document(text, badAt(testMP4Track(2, "sbtl", "tx3g"), "ftab", 8, 255)),
		"stts exceeds extent":     testMP4Document(text, badAt(audio, "stts", 11, 2)),
		"misplaced track":         testMP4Document(text, testMP4Track(2, "soun", "ec-3", testMP4Track(3, "sbtl", "tx3g"))),
		"nested open end":         testMP4Document(text, testMP4Track(2, "soun", "ec-3", []byte{0, 0, 0, 0, 'f', 'r', 'e', 'e'})),
		"truncated box":           valid[:len(valid)-1],
		"large box overflow":      bytes.Join([][]byte{valid, binary.BigEndian.AppendUint64([]byte{0, 0, 0, 1, 'f', 'r', 'e', 'e'}, math.MaxUint64)}, nil),
		"large box too small":     bytes.Join([][]byte{valid, binary.BigEndian.AppendUint64([]byte{0, 0, 0, 1, 'f', 'r', 'e', 'e'}, 15)}, nil),
		"short extended box":      bytes.Join([][]byte{valid, []byte{0, 0, 0, 1, 'f', 'r', 'e', 'e'}}, nil),
		"duplicate movie":         bytes.Join([][]byte{valid, testMP4Box("moov", testMP4MovieHeader())}, nil),
		"duplicate file type":     bytes.Join([][]byte{valid, testMP4FileType()}, nil),
		"excessive box count":     bytes.Join([][]byte{valid, bytes.Repeat(testMP4Box("free"), maxMP4Boxes)}, nil),
	}
	openMovie := bytes.Clone(valid)
	clear(openMovie[bytes.Index(openMovie, []byte("moov"))-4:][:4])
	tests["open metadata"] = openMovie
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if p, err := Plan(bytes.NewReader(input), int64(len(input))); p != nil || !errors.Is(err, ErrUnsupportedMP4) {
				t.Fatalf("Plan = %v, %v; want a complete pass-through verdict", p, err)
			}
		})
	}
}

type testMP4FailedRead struct {
	*bytes.Reader
	err    error
	cutoff int64
}

func (r testMP4FailedRead) ReadAt(buf []byte, off int64) (int, error) {
	if off >= r.cutoff {
		return 0, r.err
	}
	return r.Reader.ReadAt(buf, off)
}

func TestMP4PlanPropagatesSourceErrorsBeforeApplyingAnyEdits(t *testing.T) {
	first := testMP4Track(1, "sbtl", "tx3g")
	second := testMP4Track(2, "soun", "ec-3")
	input := testMP4Document(first, second)
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, io.ErrUnexpectedEOF, errors.New("source temporarily unavailable")} {
		t.Run(failure.Error(), func(t *testing.T) {
			r := testMP4FailedRead{Reader: bytes.NewReader(input), err: failure, cutoff: int64(len(input) - len(second))}
			if p, err := Plan(r, int64(len(input))); p != nil || err != failure {
				t.Fatalf("Plan = %v, %v; want the original source error %v", p, err, failure)
			}
		})
	}
}

func TestMP4PlanKeepsChapterLinksInSurvivingMedia(t *testing.T) {
	video := testMP4Track(1, "vide", "avc1", testMP4Chapter(3))
	subtitle := testMP4Track(2, "sbtl", "tx3g", testMP4Chapter(3))
	chapter := testMP4Track(3, "text", "text")
	input := testMP4Document(video, subtitle, chapter)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v; want the chapter link on the video to survive", p, err)
	}
	want := bytes.Clone(input)
	copy(want[len(input)-len(chapter)-len(subtitle)+4:], "free")
	got := bytes.Clone(input)
	p.Apply(got, 0)
	if !bytes.Equal(got, want) {
		t.Fatal("only the timed-text track should change")
	}

	input = testMP4Document(subtitle, chapter)
	if p, err := Plan(bytes.NewReader(input), int64(len(input))); p != nil || !errors.Is(err, ErrUnsupportedMP4) {
		t.Fatalf("Plan = %v, %v; want pass-through when the only chapter link would disappear", p, err)
	}
}

func TestMP4PlanAllowsLastMediaBoxToExtendToEOF(t *testing.T) {
	movie := testMP4Box("moov", testMP4MovieHeader(), testMP4Track(1, "sbtl", "tx3g"))
	input := bytes.Join([][]byte{
		testMP4FileType(), movie, {0, 0, 0, 0, 'm', 'd', 'a', 't', 1},
	}, nil)
	if p, err := Plan(bytes.NewReader(input), int64(len(input))); p == nil || err != nil {
		t.Fatalf("Plan = %v, %v; want overlay for fast-start layout", p, err)
	}
}

func TestMP4PlanBoundsMetadataReadCost(t *testing.T) {
	const entries = 350
	fonts := binary.BigEndian.AppendUint16(nil, entries)
	for id := range entries {
		fonts = append(binary.BigEndian.AppendUint16(fonts, uint16(id+1)), 1, 'x')
	}
	var tracks [][]byte
	for id := uint32(1); id <= 60; id++ {
		tracks = append(tracks, testMP4TrackWithTables(id, "sbtl", "tx3g", nil, fonts))
	}
	input := testMP4Document(tracks...)
	reader := &testSparseMP4{regions: []testMP4Region{{0, input}}}
	p, err := Plan(reader, int64(len(input)))
	if p != nil || !errors.Is(err, ErrUnsupportedMP4) || reader.read > maxMP4HeaderBytes ||
		reader.reads != maxMP4Reads {
		t.Fatalf("Plan = %v, %v, read %d bytes in %d calls; want bounded pass-through", p, err, reader.read, reader.reads)
	}
}
