package mkvfilter

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"sync"
	"testing"
)

func hexBytes(s string) []byte {
	p, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return p
}

func elementBytes(id string, parts ...[]byte) []byte {
	payload := bytes.Join(parts, nil)
	n := uint64(len(payload))
	width := 1
	for n >= (1<<(width*7))-1 {
		width++
	}
	n |= 1 << (width * 7)
	out := hexBytes(id)
	for i := width - 1; i >= 0; i-- {
		out = append(out, byte(n>>(8*i)))
	}
	return append(out, payload...)
}

func document(kind string, segment ...[]byte) []byte {
	header := elementBytes("1a45dfa3", elementBytes("4282", []byte(kind)))
	return append(header, elementBytes("18538067", segment...)...)
}

func track(num byte, kind []byte, codec string, extra ...[]byte) []byte {
	fields := [][]byte{
		elementBytes("d7", []byte{num}),
		elementBytes("73c5", []byte{num, 5}),
		elementBytes("83", kind),
		elementBytes("86", []byte(codec)),
	}
	return elementBytes("ae", append(extra, fields...)...)
}

func TestPlanPreservesTrackIdentityAndOffsets(t *testing.T) {
	crc := elementBytes("bf", []byte{12, 34, 56, 78})
	void := elementBytes("ec", []byte{12, 34, 56, 78})
	subCRC := elementBytes("bf", []byte{9, 8, 7, 6})
	subVoid := elementBytes("ec", []byte{9, 8, 7, 6})
	forced := elementBytes("55aa", []byte{1})
	audio := track(3, []byte{2}, "A_OPUS", crc)
	video := track(1, []byte{1}, "V_MPEG4/ISO/AVC")
	metadata := track(4, []byte{33}, "M_EXAMPLE")
	tags := elementBytes("1254c367", crc, elementBytes("7373", []byte("unchanged tags")))
	cluster := elementBytes("1f43b675", crc, bytes.Repeat([]byte{0xae, 0x83, 0x11}, 400))
	entries := [][]byte{crc, audio, video, metadata}
	projectedEntries := [][]byte{void, audio, video, metadata}
	subtitles := []string{"S_TEXT/UTF8", "S_TEXT/ASS", "S_HDMV/PGS", "S_VOBSUB", "S_UNKNOWN", "D_WEBVTT/METADATA"}
	for i, codec := range subtitles {
		kind := []byte{0, 17} // Accept a non-minimal TrackType integer.
		if codec == "D_WEBVTT/METADATA" {
			kind[1] = 33 // Legacy WebVTT metadata could be exposed as subtitles.
		}
		number := byte(i + 5)
		entries = append(entries, track(number, kind, codec, subCRC, forced))
		opaque := "M_F" + string(make([]byte, len(codec)-len("M_F")))
		projectedEntries = append(projectedEntries, track(number, []byte{0, 33}, opaque, subVoid, forced))
	}
	input := document("matroska", crc, elementBytes("1654ae6b", entries...), tags, cluster)
	want := document("matroska", void, elementBytes("1654ae6b", projectedEntries...), tags, cluster)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}

	got := bytes.Clone(input)
	p.Apply(got, 0)
	if !bytes.Equal(got, want) {
		t.Fatalf("full projection differs from expected bytes")
	}

	// An expanded or overlapping read must overlay only patch bytes in its
	// own buffer, even if several readers use the same plan concurrently.
	var wg sync.WaitGroup
	for offset := 0; offset < len(input); offset += 3 {
		wg.Go(func() {
			end := min(offset+13, len(input))
			got := bytes.Clone(input[offset:end])
			p.Apply(got, int64(offset))
			if !bytes.Equal(got, want[offset:end]) {
				t.Errorf("projection of bytes %d:%d differs", offset, end)
			}
		})
	}
	wg.Wait()
	p.Apply(nil, 0)
	p.Apply([]byte{1, 2}, 1<<63-1)
	p.Apply([]byte{1, 2}, -1)
}

func TestPlanReadsTracksThroughSeekHead(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	seekHead := func(position int) []byte {
		return elementBytes("114d9b74", elementBytes("4dbb",
			elementBytes("53ab", hexBytes("1654ae6b")),
			elementBytes("53ac", []byte{byte(position >> 8), byte(position)})))
	}
	cluster := elementBytes("1f43b675", make([]byte, 4096))
	segment := [][]byte{seekHead(len(seekHead(0)) + len(cluster)), cluster, tracks}
	input := document("matroska", segment...)
	trackStart := len(input) - len(tracks)
	reader := &metadataOnlyReader{
		Reader:       bytes.NewReader(input),
		forbiddenLo:  int64(trackStart - len(cluster) + 12),
		forbiddenEnd: int64(trackStart),
	}
	p, err := Plan(reader, int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if reader.bytesRead > 256 {
		t.Fatalf("Plan read %d bytes while looking up Tracks", reader.bytesRead)
	}
	got := bytes.Clone(input[trackStart:])
	p.Apply(got, int64(trackStart))
	want := elementBytes("1654ae6b", track(1, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00"))
	if !bytes.Equal(got, want) {
		t.Fatalf("seek-target Tracks = %x, want %x", got, want)
	}
}

func TestPlanRejectsSeekHeadToTracksInsideLaterCluster(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	seekHead := func(position int) []byte {
		return elementBytes("114d9b74", elementBytes("4dbb",
			elementBytes("53ab", hexBytes("1654ae6b")),
			elementBytes("53ac", []byte{byte(position)})))
	}
	first := elementBytes("1f43b675", []byte{0xe7, 0x81, 0})
	second := elementBytes("1f43b675", tracks)
	target := len(seekHead(0)) + len(first) + len(second) - len(tracks)
	input := document("matroska", seekHead(target), first, second)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if p != nil || !errors.Is(err, ErrFormat) {
		t.Fatalf("Plan = %v, %v; want format error", p, err)
	}
}

type testIndexEntry struct {
	id  string
	pos int
}

func indexEntries(entries ...testIndexEntry) []byte {
	var seekEntries [][]byte
	for _, entry := range entries {
		var position [4]byte
		binary.BigEndian.PutUint32(position[:], uint32(entry.pos))
		seekEntries = append(seekEntries, elementBytes("4dbb",
			elementBytes("53ab", hexBytes(entry.id)), elementBytes("53ac", position[:])))
	}
	return elementBytes("114d9b74", seekEntries...)
}

func TestPlanProjectsRecurringTracks(t *testing.T) {
	crcAnd := func(content []byte) [][]byte {
		var checksum [4]byte
		binary.LittleEndian.PutUint32(checksum[:], crc32.ChecksumIEEE(content))
		return [][]byte{elementBytes("bf", checksum[:]), content}
	}
	entry := track(1, []byte{17}, "S_TEXT/ASS")
	entryChildren := crcAnd(entry[2:])
	checksummedEntry := elementBytes("ae", entryChildren...)
	block := elementBytes("1654ae6b", crcAnd(checksummedEntry)...)
	cluster := elementBytes("1f43b675", make([]byte, 4096))
	for _, indexed := range []bool{false, true} {
		var index []byte
		if indexed {
			entries := []testIndexEntry{
				{id: "1654ae6b", pos: 0},
				{id: "1654ae6b", pos: len(block)},
				{id: "1f43b675", pos: 2 * len(block)},
				{id: "1654ae6b", pos: 2*len(block) + len(cluster)},
			}
			size := len(indexEntries(entries...))
			for i := range entries {
				entries[i].pos += size
			}
			index = indexEntries(entries...)
		}
		input := document("matroska", index, block, block, cluster, block)
		p, err := Plan(bytes.NewReader(input), int64(len(input)))
		if err != nil || p == nil {
			t.Fatalf("indexed=%v: Plan = %v, %v", indexed, p, err)
		}

		wantEntry := track(1, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00")
		entryChildren[0][0] = 0xec
		wantEntry = elementBytes("ae", entryChildren[0], wantEntry[2:])
		outerCRC := bytes.Clone(block[5:11])
		outerCRC[0] = 0xec
		wantBlock := elementBytes("1654ae6b", outerCRC, wantEntry)
		want := document("matroska", index, wantBlock, wantBlock, cluster, wantBlock)
		got := bytes.Clone(input)
		p.Apply(got, 0)
		if !bytes.Equal(got, want) {
			t.Fatalf("indexed=%v: recurring Tracks or their checksums were not projected", indexed)
		}
		// First reader starts inside the last recurring Tracks element.
		offset := bytes.LastIndex(input, []byte("S_TEXT/ASS"))
		got = bytes.Clone(input[offset : offset+4])
		p.Apply(got, int64(offset))
		if !bytes.Equal(got, want[offset:offset+4]) {
			t.Fatalf("indexed=%v: first read at later Tracks = %x", indexed, got)
		}
	}
}

func TestPlanUsesIndexForLargeFile(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", make([]byte, 256<<10))
	entries := []testIndexEntry{{id: "1654ae6b"}}
	for i := 0; i < 20; i++ {
		entries = append(entries, testIndexEntry{id: "1f43b675", pos: len(tracks) + i*len(cluster)})
	}
	size := len(indexEntries(entries...))
	for i := range entries {
		entries[i].pos += size
	}
	input := document("matroska", indexEntries(entries...), tracks, bytes.Repeat(cluster, 20))
	start := len(input) - 20*len(cluster)
	reader := &metadataOnlyReader{
		Reader:       bytes.NewReader(input),
		forbiddenLo:  int64(start + maxElementHeader),
		forbiddenEnd: int64(len(input)),
	}
	p, err := Plan(reader, int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if reader.bytesRead > 1024 {
		t.Fatalf("Plan read %d bytes for a bounded indexed file", reader.bytesRead)
	}
}

type metadataOnlyReader struct {
	*bytes.Reader
	forbiddenLo  int64
	forbiddenEnd int64
	bytesRead    int
	reads        int
}

var errUnavailable = errors.New("torrent range unavailable")

func (r *metadataOnlyReader) ReadAt(p []byte, off int64) (int, error) {
	if off < r.forbiddenEnd && off+int64(len(p)) > r.forbiddenLo {
		return 0, errUnavailable
	}
	n, err := r.Reader.ReadAt(p, off)
	r.reads++
	r.bytesRead += n
	return n, err
}

func TestPlanNoOp(t *testing.T) {
	for name, input := range map[string][]byte{
		"short signature": hexBytes("1a45df"),
		"other container": []byte("this is not EBML"),
		"other EBML doc":  document("webm"),
		"without subtitles": document("matroska", elementBytes("1654ae6b",
			elementBytes("bf", []byte{1, 2, 3, 4}),
			track(1, []byte{1}, "V_MPEG4/ISO/AVC"),
		)),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Plan(bytes.NewReader(input), int64(len(input)))
			if p != nil || err != nil {
				t.Fatalf("Plan = %v, %v; want nil, nil", p, err)
			}
			p.Apply(input, 0)
		})
	}
}

func TestPlanRejectsMalformedOrUnboundedMetadata(t *testing.T) {
	header := elementBytes("1a45dfa3", elementBytes("4282", []byte("matroska")))
	tracks := func(fields ...[]byte) []byte {
		return document("matroska", elementBytes("1654ae6b", fields...))
	}
	for name, input := range map[string][]byte{
		"zero width":         hexBytes("1a45dfa300"),
		"truncated header":   hexBytes("1a45dfa38b4282"),
		"missing doc type":   elementBytes("1a45dfa3"),
		"missing segment":    header,
		"missing tracks":     document("matroska", elementBytes("1f43b675")),
		"unknown tracks":     document("matroska", hexBytes("1654ae6bff")),
		"truncated children": tracks(hexBytes("ae83d78200")),
		"missing codec":      tracks(elementBytes("ae", hexBytes("d7810173c58101838111"))),
		"duplicate track":    tracks(track(2, []byte{17}, "S_TEXT/ASS"), track(2, []byte{2}, "A_AAC")),
		"invalid unsigned":   tracks(track(2, []byte{0, 0, 0, 0, 0, 0, 0, 0, 17}, "S_TEXT/ASS")),
		"short codec":        tracks(track(2, []byte{17}, "S_")),
		"invalid CRC":        tracks(elementBytes("bf", []byte{1, 2}), track(1, []byte{17}, "S_TEXT/ASS")),
		"excessive elements": tracks(bytes.Repeat([]byte{0xec, 0x80}, 1<<14)),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Plan(bytes.NewReader(input), int64(len(input)))
			if p != nil || !errors.Is(err, ErrFormat) {
				t.Fatalf("Plan = %v, %v; want a format error", p, err)
			}
		})
	}
}

type shortReader struct{}

func (shortReader) ReadAt([]byte, int64) (int, error) { return 0, nil }

func TestPlanDefiniteDocuments(t *testing.T) {
	movie := document("matroska", elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS")))
	projected := document("matroska", elementBytes("1654ae6b", track(1, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00")))
	input := bytes.Join([][]byte{movie, elementBytes("ec", []byte("padding")), movie}, nil)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil {
		t.Fatal(err)
	}
	got := bytes.Clone(input)
	p.Apply(got, 0)
	want := bytes.Join([][]byte{projected, elementBytes("ec", []byte("padding")), projected}, nil)
	if !bytes.Equal(got, want) {
		t.Fatal("both documents must be projected")
	}

	corrupt := append(bytes.Clone(movie), []byte("truncated next document")...)
	p, err = Plan(bytes.NewReader(corrupt), int64(len(corrupt)))
	if p != nil || !errors.Is(err, ErrFormat) {
		t.Fatalf("trailing corruption = %v, %v; want format error", p, err)
	}
}

func TestPlanSkipsLargeCodecPrivate(t *testing.T) {
	types := []byte{17}
	private := bytes.Repeat([]byte{0x42}, 2<<20)
	cluster := elementBytes("1f43b675", []byte{0xe7, 0x81, 0x00})
	tracks := elementBytes("1654ae6b", track(2, types, "S_TEXT/ASS", elementBytes("63a2", private)))
	input := document("matroska", tracks, cluster)
	start := int64(bytes.Index(input, private))
	reader := &metadataOnlyReader{
		Reader:       bytes.NewReader(input),
		forbiddenLo:  start + 8192,
		forbiddenEnd: start + int64(len(private)) - 8192,
	}
	p, err := Plan(reader, int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if reader.bytesRead > 16384 {
		t.Fatalf("Plan read %d bytes while skipping CodecPrivate", reader.bytesRead)
	}
	output := bytes.Clone(input)
	p.Apply(output, 0)
	if !bytes.Contains(output, []byte{'M', '_', 'F', 0}) || !bytes.Equal(output[start:start+int64(len(private))], private) {
		t.Fatal("projection must update CodecID and preserve CodecPrivate")
	}
}

func TestPlanBoundsSparseMetadataReads(t *testing.T) {
	payload := bytes.Repeat(elementBytes("ec", make([]byte, 4096)), 300)
	input := document("matroska", elementBytes("1654ae6b", payload))
	reader := &metadataOnlyReader{Reader: bytes.NewReader(input)}
	p, err := Plan(reader, int64(len(input)))
	if p != nil || !errors.Is(err, ErrFormat) {
		t.Fatalf("Plan = %v, %v; want format error", p, err)
	}
	if reader.bytesRead < maxMetadataBytes || reader.bytesRead > maxMetadataBytes+128 {
		t.Fatalf("Plan read %d bytes; want to stop at the metadata ceiling", reader.bytesRead)
	}
}

func unknownSizeDocument(elements ...[]byte) []byte {
	header := elementBytes("1a45dfa3", elementBytes("4282", []byte("matroska")))
	return append(append(header, hexBytes("18538067ff")...), bytes.Join(elements, nil)...)
}

func TestPlanFindsUnknownSizeDocumentBoundary(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", make([]byte, 4096))
	last := document("matroska", tracks)
	first := unknownSizeDocument(tracks, cluster)
	for _, tail := range [][]byte{nil, last} {
		input := bytes.Join([][]byte{first, tail}, nil)
		reader := &metadataOnlyReader{
			Reader:       bytes.NewReader(input),
			forbiddenLo:  int64(len(first) - len(cluster) + maxElementHeader),
			forbiddenEnd: int64(len(first)),
		}
		p, err := Plan(reader, int64(len(input)))
		if err != nil || p == nil {
			t.Fatalf("Plan = %v, %v", p, err)
		}
		if reader.bytesRead > 512 {
			t.Fatalf("Plan read %d bytes while checking a Segment boundary", reader.bytesRead)
		}
		// The first requested bytes can be in either document.
		offset := bytes.LastIndex(input, []byte("S_TEXT/ASS"))
		got := bytes.Clone(input[offset : offset+4])
		p.Apply(got, int64(offset))
		if !bytes.Equal(got, []byte{'M', '_', 'F', 0}) {
			t.Fatalf("projection of bytes at %d = %x", offset, got)
		}
	}
}

func TestPlanRejectsUnprovableUnknownSizeSegment(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", make([]byte, 4096))
	for name, input := range map[string][]byte{
		"unknown block size": unknownSizeDocument(tracks, hexBytes("1f43b675ffa3ff")),
		"bare segment":       unknownSizeDocument(tracks, cluster, elementBytes("18538067", tracks)),
	} {
		t.Run(name, func(t *testing.T) {
			reader := &metadataOnlyReader{Reader: bytes.NewReader(input)}
			p, err := Plan(reader, int64(len(input)))
			if p != nil || !errors.Is(err, ErrFormat) {
				t.Fatalf("Plan = %v, %v; want format error", p, err)
			}
			if reader.bytesRead > 512 {
				t.Fatalf("Plan read %d bytes on an unsupported Segment", reader.bytesRead)
			}
		})
	}
}

func TestPlanAcceptsManyNearbyClusterHeaders(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", make([]byte, 4096))
	input := unknownSizeDocument(tracks, bytes.Repeat(cluster, 100), tracks)
	reader := &metadataOnlyReader{Reader: bytes.NewReader(input)}
	p, err := Plan(reader, int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if reader.bytesRead > 4096 {
		t.Fatalf("Plan read %d bytes while checking nearby Cluster headers", reader.bytesRead)
	}
	if len(p.patches) != 4 {
		t.Fatalf("Plan returned %d patches; want track and codec edits in both copies", len(p.patches))
	}
}

func TestPlanDocTypeStopsAtFirstNUL(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	input := document("matroska\x00extra", tracks)
	p, err := Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	input = document("webm\x00matroska", tracks)
	p, err = Plan(bytes.NewReader(input), int64(len(input)))
	if err != nil || p != nil {
		t.Fatalf("Plan = %v, %v, want nil no-op for non-Matroska DocType", p, err)
	}
}

func TestPlanPreservesReadErrors(t *testing.T) {
	input := document("matroska", elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS")))
	for _, tc := range []struct {
		reader io.ReaderAt
		err    error
	}{
		{&metadataOnlyReader{Reader: bytes.NewReader(input), forbiddenLo: 16, forbiddenEnd: int64(len(input))}, errUnavailable},
		{shortReader{}, io.ErrUnexpectedEOF},
	} {
		p, err := Plan(tc.reader, int64(len(input)))
		if p != nil || !errors.Is(err, tc.err) || errors.Is(err, ErrFormat) {
			t.Fatalf("Plan = %v, %v; want original read error %v", p, err, tc.err)
		}
	}
}

func FuzzProjection(f *testing.F) {
	f.Add(document("matroska", elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))))
	f.Add(hexBytes("1a45dfa38b4282"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := Plan(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return
		}
		want := bytes.Clone(data)
		p.Apply(want, 0)
		split := len(data) / 2
		got := bytes.Clone(data)
		p.Apply(got[split:], int64(split))
		p.Apply(got[:split], 0)
		if !bytes.Equal(got, want) {
			t.Fatal("split projection differs")
		}
	})
}
