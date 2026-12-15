package mkvfilter

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestPlanPreservesMatroskaTrailingPadding(t *testing.T) {
	info := elementBytes("1549a966", elementBytes("2ad7b1", hexBytes("0f4240")))
	cluster := elementBytes("1f43b675",
		elementBytes("e7", []byte{0}),
		elementBytes("a3", []byte{0x81, 0, 0, 0x80, 'v'}),
	)
	makeSeekHead := func(position int) []byte {
		return indexEntries(testIndexEntry{id: "1654ae6b", pos: position})
	}
	seekHead := makeSeekHead(len(makeSeekHead(0)) + len(info))
	makeDocument := func(subtitleType byte, codec string) []byte {
		tracks := elementBytes("1654ae6b",
			track(1, []byte{1}, "V_MPEG4/ISO/AVC"),
			track(2, []byte{subtitleType}, codec),
		)
		return document("matroska", seekHead, info, tracks, cluster)
	}
	const codec = "S_TEXT/UTF8"
	source := makeDocument(17, codec)
	projected := makeDocument(33, "M_F"+string(make([]byte, len(codec)-len("M_F"))))
	void := elementBytes("ec", make([]byte, 688))
	for _, tc := range []struct {
		name      string
		padding   []byte
		secondDoc bool
	}{
		{name: "segment ends at EOF"},
		{name: "one zero byte", padding: []byte{0}},
		{name: "691 zero bytes", padding: make([]byte, 691)},
		{name: "1024 zero bytes", padding: make([]byte, 1024)},
		{name: "valid trailing Void", padding: void},
		{name: "padding after second document", padding: make([]byte, 17), secondDoc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, want := bytes.Clone(source), bytes.Clone(projected)
			if tc.secondDoc {
				input = append(input, source...)
				want = append(want, projected...)
			}
			input = append(input, tc.padding...)
			want = append(want, tc.padding...)
			p, err := Plan(bytes.NewReader(input), int64(len(input)))
			if p == nil || err != nil {
				t.Fatalf("Plan = %v, %v; want a subtitle projection", p, err)
			}
			got := bytes.Clone(input)
			p.Apply(got, 0)
			if len(got) != len(input) || !bytes.Equal(got, want) {
				t.Fatal("projection must preserve the file size and all bytes outside the subtitle edits")
			}
		})
	}
}

type continuationReader struct {
	io.ReaderAt
	offset int64
	reads  int
}

func (r *continuationReader) ReadAt(p []byte, off int64) (int, error) {
	if off == r.offset {
		r.reads++
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestPlanReadsShortMatroskaContinuationHeaderOnce(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	source := document("matroska", tracks)
	cluster := elementBytes("1f43b675", make([]byte, 128))
	second := document("matroska", tracks, cluster)
	for _, tc := range []struct {
		name         string
		continuation []byte
		payloadFrom  int
	}{
		{name: "Void", continuation: elementBytes("ec", make([]byte, 128))},
		{name: "second document", continuation: second, payloadFrom: len(second) - len(cluster)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := bytes.Join([][]byte{source, tc.continuation}, nil)
			reader := &continuationReader{
				ReaderAt: &metadataOnlyReader{
					Reader:       bytes.NewReader(input),
					forbiddenLo:  int64(len(source) + tc.payloadFrom + maxElementHeader),
					forbiddenEnd: int64(len(input)),
				},
				offset: int64(len(source)),
			}
			p, err := Plan(reader, int64(len(input)))
			if p == nil || err != nil {
				t.Fatalf("Plan = %v, %v; want a subtitle projection", p, err)
			}
			if reader.reads != 1 {
				t.Fatalf("continuation header was read %d times; want one read", reader.reads)
			}
		})
	}
}

func TestPlanRejectsInvalidMatroskaTrailingPadding(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	source := document("matroska", tracks)
	zeroes := make([]byte, 691)
	for name, input := range map[string][]byte{
		"1025 zero bytes":          bytes.Join([][]byte{source, make([]byte, 1025)}, nil),
		"last byte is nonzero":     bytes.Join([][]byte{source, zeroes[:690], {1}}, nil),
		"gap before next document": bytes.Join([][]byte{source, []byte{0}, source}, nil),
		"padding after Void":       bytes.Join([][]byte{source, elementBytes("ec"), zeroes}, nil),
		"padding inside Segment":   document("matroska", tracks, zeroes),
		"unknown-size Segment":     unknownSizeDocument(tracks, zeroes),
		"truncated Segment":        source[:len(source)-1],
		"truncated next header":    append(bytes.Clone(source), hexBytes("1a45df")...),
		"invalid subtitle entry":   append(document("matroska", elementBytes("1654ae6b", track(1, []byte{17}, "S_"))), zeroes...),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Plan(bytes.NewReader(input), int64(len(input)))
			if p != nil || !errors.Is(err, ErrFormat) {
				t.Fatalf("Plan = %v, %v; want a format error", p, err)
			}
		})
	}
}

func TestPlanPreservesMatroskaTrailingPaddingReadErrors(t *testing.T) {
	source := document("matroska", elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS")))
	input := append(source, make([]byte, 691)...)
	size := int64(len(input))
	for _, tc := range []struct {
		name   string
		reader io.ReaderAt
		err    error
	}{
		{
			name: "unavailable final byte",
			reader: &metadataOnlyReader{
				Reader:       bytes.NewReader(input),
				forbiddenLo:  size - 1,
				forbiddenEnd: size,
			},
			err: errUnavailable,
		},
		{
			name:   "EOF before declared file end",
			reader: bytes.NewReader(input[:len(input)-1]),
			err:    io.EOF,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Plan(tc.reader, size)
			if p != nil || !errors.Is(err, tc.err) || errors.Is(err, ErrFormat) {
				t.Fatalf("Plan = %v, %v; want original read error %v", p, err, tc.err)
			}
		})
	}
}
