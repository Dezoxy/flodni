package mkvfilter

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestCachedProjectionRoundTrip(t *testing.T) {
	crc := elementBytes("bf", []byte{1, 2, 3, 4})
	tracks := elementBytes("1654ae6b", crc,
		track(1, []byte{1}, "V_MPEG4/ISO/AVC"),
		track(2, []byte{17}, "S_TEXT/UTF8", crc))
	source := document("matroska", crc, tracks, elementBytes("1f43b675", []byte{1, 2, 3}))
	size := int64(len(source))
	original, err := Plan(bytes.NewReader(source), size)
	if err != nil || original == nil {
		t.Fatalf("plan = %v, %v", original, err)
	}
	data, ok := EncodeCachedProjection(original, size)
	if !ok {
		t.Fatal("could not encode a valid plan")
	}
	cached, ok := DecodeCachedProjection(data, size)
	if !ok || cached == nil {
		t.Fatalf("decoded plan = %v, accepted = %v", cached, ok)
	}
	clear(data) // Decoding must not retain caller-owned bytes.
	for offset := 0; offset < len(source); offset++ {
		end := min(offset+11, len(source))
		got, want := bytes.Clone(source[offset:end]), bytes.Clone(source[offset:end])
		cached.Apply(got, int64(offset))
		original.Apply(want, int64(offset))
		if !bytes.Equal(got, want) {
			t.Fatalf("projection differs at %d:%d: %x vs %x", offset, end, got, want)
		}
	}
	noOp, ok := EncodeCachedProjection(nil, size)
	if !ok || len(noOp) != 0 {
		t.Fatalf("encoded no-op = %x, accepted = %v", noOp, ok)
	}
	if decoded, ok := DecodeCachedProjection(noOp, size); !ok || decoded != nil {
		t.Fatalf("decoded no-op = %v, accepted = %v", decoded, ok)
	}
}

func TestCachedProjectionRejectsInvalidEdits(t *testing.T) {
	const size int64 = 128
	edit := func(offset uint64, span uint32, kind byte) []byte {
		record := binary.BigEndian.AppendUint64(nil, offset)
		record = binary.BigEndian.AppendUint32(record, span)
		return append(record, kind)
	}
	for name, payload := range map[string][]byte{
		"truncated":          edit(15, 1, cachedEditCRC)[:cachedEditBytes-1],
		"unknown kind":       edit(15, 1, 255),
		"zero width":         edit(15, 0, cachedEditCRC),
		"wrong CRC width":    edit(15, 2, cachedEditCRC),
		"wrong type width":   edit(15, 2, cachedEditTrackType),
		"wrong codec width":  edit(15, 2, cachedEditCodec),
		"after file":         edit(uint64(size), 1, cachedEditCRC),
		"range crosses EOF":  edit(uint64(size)-1, 3, cachedEditCodec),
		"unsigned overflow":  edit(math.MaxUint64, 1, cachedEditCRC),
		"before metadata":    edit(0, 1, cachedEditCRC),
		"overlap":            append(edit(15, 8, cachedEditCodec), edit(20, 1, cachedEditTrackType)...),
		"duplicate position": append(edit(15, 1, cachedEditCRC), edit(15, 1, cachedEditTrackType)...),
		"unordered":          append(edit(15, 1, cachedEditCRC), edit(10, 1, cachedEditTrackType)...),
		"count limit":        make([]byte, cachedEditBytes*(maxCachedProjectionEdits+1)),
	} {
		t.Run(name, func(t *testing.T) {
			if projection, ok := DecodeCachedProjection(payload, size); ok || projection != nil {
				t.Fatalf("accepted invalid cached edit: %v", projection)
			}
		})
	}
	withSpan := append(edit(16, 1, cachedEditTrackType), edit(17, maxCachedProjectionSpan, cachedEditCodec)...)
	if p, ok := DecodeCachedProjection(withSpan, math.MaxInt64); ok || p != nil {
		t.Fatalf("accepted total edit span over limit: %v", p)
	}
	unsupported := &Projection{patches: []patch{{offset: 15, size: 1, data: []byte{42}}}}
	if data, ok := EncodeCachedProjection(unsupported, size); ok || data != nil {
		t.Fatalf("encoded a plan containing arbitrary replacement bytes: %x", data)
	}
	many := &Projection{patches: make([]patch, maxCachedProjectionEdits+1)}
	if data, ok := EncodeCachedProjection(many, size); ok || data != nil {
		t.Fatalf("encoded a plan above the edit limit: %x", data)
	}
	tooWide := &Projection{patches: []patch{{offset: 15, size: maxCachedProjectionSpan + 1, data: []byte(opaqueCodec)}}}
	if data, ok := EncodeCachedProjection(tooWide, math.MaxInt64); ok || data != nil {
		t.Fatalf("encoded a plan above the span limit: %x", data)
	}
}

func TestCachedProjectionSizeLimitKeepsLargePlanUsable(t *testing.T) {
	for _, trackCount := range []int{150, 151} {
		var tracks [][]byte
		for i := 1; i <= trackCount; i++ {
			tracks = append(tracks, track(byte(i), []byte{17}, "S_TEXT/UTF8"))
		}
		source := document("matroska", elementBytes("1654ae6b", tracks...))
		size := int64(len(source))
		projection, err := Plan(bytes.NewReader(source), size)
		if err != nil || projection == nil {
			t.Fatalf("plan for %d tracks = %v, %v", trackCount, projection, err)
		}
		got := bytes.Clone(source)
		projection.Apply(got, 0)
		if bytes.Count(got, []byte(opaqueCodec)) != trackCount {
			t.Fatalf("live plan did not hide all %d subtitle tracks", trackCount)
		}
		encoded, ok := EncodeCachedProjection(projection, size)
		if ok != (trackCount == 150) {
			t.Fatalf("encoded %d-track plan into %d bytes: accepted=%v", trackCount, len(encoded), ok)
		}
	}
}

func FuzzCachedProjection(f *testing.F) {
	f.Add([]byte{}, int64(64), int64(0))
	f.Add([]byte{}, int64(-1), int64(0))

	ordered := &Projection{patches: []patch{
		{offset: 4, size: 1, data: []byte{idVoid}},
		{offset: 5, size: 1, data: []byte{trackMetadata}},
		{offset: 7, size: 10, data: []byte(opaqueCodec)},
	}}
	payload, ok := EncodeCachedProjection(ordered, 64)
	if !ok {
		f.Fatal("cannot encode ordered seed")
	}
	f.Add(payload, int64(64), int64(7))
	f.Add(payload, int64(8), int64(0))
	unknownKind := bytes.Clone(payload)
	unknownKind[cachedEditBytes-1] = 255
	f.Add(unknownKind, int64(64), int64(0))

	large := &Projection{}
	for i := 0; i < maxCachedProjectionEdits; i += 2 {
		offset := 16 + int64(i)*8
		large.patches = append(large.patches,
			patch{offset: offset, size: 1, data: []byte{trackMetadata}},
			patch{offset: offset + 2, size: 4, data: []byte(opaqueCodec)},
		)
	}
	payload, ok = EncodeCachedProjection(large, math.MaxInt64)
	if !ok {
		f.Fatal("cannot encode maximum edit count seed")
	}
	f.Add(payload, int64(math.MaxInt64), int64(math.MaxInt64)-2)

	f.Fuzz(func(t *testing.T, data []byte, size, offset int64) {
		projection, ok := DecodeCachedProjection(data, size)
		if !ok {
			if projection != nil {
				t.Fatal("invalid payload returned a projection")
			}
			return
		}
		canonical, ok := EncodeCachedProjection(projection, size)
		if !ok || !bytes.Equal(canonical, data) {
			t.Fatalf("accepted payload did not round trip, got %x", canonical)
		}

		const guard = 0xa5
		buf := bytes.Repeat([]byte{guard}, 34)
		projection.Apply(buf[1:33], offset)
		if buf[0] != guard || buf[33] != guard {
			t.Fatal("projection modified bytes outside the supplied slice")
		}
	})
}

func TestMP4CachedProjectionPreservesTypeBytesAndRejectsMixedFormats(t *testing.T) {
	const size = 100
	original := &Projection{patches: []patch{
		{offset: 12, size: 4, data: []byte("free")},
		{offset: 32, size: 4, data: []byte("free")},
	}}
	encoded, ok := EncodeCachedProjection(original, size)
	if !ok {
		t.Fatal("MP4 type edits must be cacheable")
	}
	cached, ok := DecodeCachedProjection(encoded, size)
	if !ok || cached == nil {
		t.Fatal("MP4 type edits did not decode")
	}
	projected := bytes.Repeat([]byte{'x'}, size)
	cached.Apply(projected, 0)
	if string(projected[11:17]) != "xfreex" || string(projected[31:37]) != "xfreex" {
		t.Fatal("cached MP4 types were not replaced in place")
	}
	mkv := &Projection{patches: []patch{{offset: 42, size: 1, data: []byte{idVoid}}}}
	mkvBytes, ok := EncodeCachedProjection(mkv, size)
	if !ok {
		t.Fatal("could not encode fixture MKV edit")
	}
	badWidth := bytes.Clone(encoded)
	badWidth[11] = 3
	for name, payload := range map[string][]byte{
		"wrong MP4 width": badWidth,
		"mixed families":  append(bytes.Clone(encoded), mkvBytes...),
	} {
		t.Run(name, func(t *testing.T) {
			if projection, ok := DecodeCachedProjection(payload, size); ok || projection != nil {
				t.Fatal("accepted invalid cached MP4 record")
			}
		})
	}
	original.patches = append(original.patches, mkv.patches...)
	if data, ok := EncodeCachedProjection(original, size); ok || data != nil {
		t.Fatal("encoded incompatible edit families in the same record")
	}
}
