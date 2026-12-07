package mkvfilter

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// sparseClusters represents a long stream of timestamped Clusters with
// large padded payloads, without allocating those payloads in the test.
type sparseClusters struct {
	prefix, suffix []byte
	clusterHeader  []byte
	clusterSize    int64
	clusterCount   int64
	reads          int
}

func (r *sparseClusters) suffixAt() int64 {
	return int64(len(r.prefix)) + r.clusterSize*r.clusterCount
}

func (r *sparseClusters) size() int64 {
	return r.suffixAt() + int64(len(r.suffix))
}

func (r *sparseClusters) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	if off < int64(len(r.prefix)) {
		n := copy(p, r.prefix[off:])
		return n + copy(p[n:], r.clusterHeader), nil
	}
	if off >= r.suffixAt() {
		return bytes.NewReader(r.suffix).ReadAt(p, off-r.suffixAt())
	}
	if (off-int64(len(r.prefix)))%r.clusterSize != 0 {
		return 0, errUnavailable // A correct planner only visits Cluster boundaries.
	}
	return copy(p, r.clusterHeader), nil
}

func TestPlanExtendsAcrossLongSparseUnknownSizeSegment(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", elementBytes("e7", []byte{0}),
		elementBytes("ec", make([]byte, 1<<18)))
	reader := &sparseClusters{
		prefix:        unknownSizeDocument(tracks),
		suffix:        append(bytes.Clone(tracks), document("matroska", tracks)...),
		clusterHeader: cluster[:maxElementHeader],
		clusterSize:   int64(len(cluster)),
		clusterCount:  maxMetadataElements + 32,
	}
	extended := 0
	p, err := PlanWithOptions(reader, reader.size(), PlanOptions{
		OnExtendedScan: func() { extended++ },
	})
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if extended != 1 {
		t.Fatalf("extended scan called observer %d times", extended)
	}
	if reader.reads > int(reader.clusterCount)+64 {
		t.Fatalf("probe read %d ranges for %d size-declared Clusters", reader.reads, reader.clusterCount)
	}
	offset := int64(bytes.LastIndex(reader.suffix, []byte("S_TEXT/ASS")))
	got := bytes.Clone(reader.suffix[offset : offset+4])
	p.Apply(got, reader.suffixAt()+offset)
	if !bytes.Equal(got, []byte{'M', '_', 'F', 0}) || len(p.patches) != 6 {
		t.Fatalf("projection of first read in third Tracks = %x, with %d patches", got, len(p.patches))
	}
}

func TestPlanExtendsLargeSeekHeadWithoutScanningClusters(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	cluster := elementBytes("1f43b675", elementBytes("e7", []byte{0}))
	entries := make([]testIndexEntry, 1, maxMetadataElements+33)
	entries[0] = testIndexEntry{id: "1654ae6b"}
	for i := 0; i < maxMetadataElements+32; i++ {
		entries = append(entries, testIndexEntry{id: "1f43b675", pos: len(tracks) + i*len(cluster)})
	}
	size := len(indexEntries(entries...))
	for i := range entries {
		entries[i].pos += size
	}
	clusters := bytes.Repeat(cluster, len(entries)-1)
	input := document("matroska", indexEntries(entries...), tracks, clusters)
	reader := &metadataOnlyReader{
		Reader:       bytes.NewReader(input),
		forbiddenLo:  int64(len(input) - len(clusters) + maxElementHeader),
		forbiddenEnd: int64(len(input)),
	}
	extended := 0
	p, err := PlanWithOptions(reader, int64(len(input)), PlanOptions{
		OnExtendedScan: func() { extended++ },
	})
	if err != nil || p == nil || extended != 1 {
		t.Fatalf("Plan = %v, %v; observer called %d times", p, err, extended)
	}
}

type cancelableReader struct {
	*bytes.Reader
	ctx context.Context
}

func (r cancelableReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.ReadAt(p, off)
}

func TestPlanExtendedWalkObservesReaderCancellation(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	input := unknownSizeDocument(tracks, hexBytes("1f43b675ffe78100"), elementBytes("a3", []byte{0x81, 0, 0, 0x80}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := PlanWithOptions(cancelableReader{Reader: bytes.NewReader(input), ctx: ctx}, int64(len(input)), PlanOptions{
		OnExtendedScan: cancel,
	})
	if p != nil || !errors.Is(err, context.Canceled) || errors.Is(err, ErrFormat) {
		t.Fatalf("Plan = %v, %v; want source cancellation", p, err)
	}
}

func TestPlanWalksUnknownSizeClusters(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{17}, "S_TEXT/ASS"))
	wantTracks := elementBytes("1654ae6b", track(1, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00"))
	// Bytes resembling document, Tracks, and Cluster headers in a frame
	// are media data. A structural walk jumps over them.
	frame := append(hexBytes("81000080"), unknownSizeDocument(tracks)...)
	simple := elementBytes("a3", frame)
	group := elementBytes("a0", elementBytes("a1", frame))
	cluster := func(timestamp byte, parts ...[]byte) []byte {
		return append(hexBytes("1f43b675ff"), bytes.Join(append([][]byte{
			elementBytes("e7", []byte{timestamp}),
		}, parts...), nil)...)
	}
	first := cluster(0, bytes.Repeat(simple, maxMetadataElements+1), group)
	second := cluster(1, group, simple)
	input := append(unknownSizeDocument(tracks, first, second, tracks), document("matroska", tracks)...)
	want := append(unknownSizeDocument(wantTracks, first, second, wantTracks), document("matroska", wantTracks)...)
	reader := &metadataOnlyReader{Reader: bytes.NewReader(input)}
	p, err := Plan(reader, int64(len(input)))
	if err != nil || p == nil {
		t.Fatalf("Plan = %v, %v", p, err)
	}
	if reader.reads > 100 {
		t.Fatalf("probe issued %d reads walking nearby block headers", reader.reads)
	}
	got := bytes.Clone(input)
	p.Apply(got, 0)
	if !bytes.Equal(got, want) {
		t.Fatal("whole projection changed a Cluster or missed a Tracks copy")
	}
	for _, offset := range []int{50, len(input) / 2, len(input) - 70} {
		got := bytes.Clone(input[offset : offset+23])
		p.Apply(got, int64(offset))
		if !bytes.Equal(got, want[offset:offset+23]) {
			t.Fatalf("projection at random offset %d differs", offset)
		}
	}
}
