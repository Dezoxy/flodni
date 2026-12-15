// Package mkvfilter projects same-length media views with selected embedded
// subtitles hidden. The source and its media blocks remain intact.
package mkvfilter

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
)

const (
	idEBML        = 0x1a45dfa3
	idDocType     = 0x4282
	idSegment     = 0x18538067
	idInfo        = 0x1549a966
	idSeekHead    = 0x114d9b74
	idSeek        = 0x4dbb
	idSeekID      = 0x53ab
	idSeekPos     = 0x53ac
	idCluster     = 0x1f43b675
	idTracks      = 0x1654ae6b
	idCues        = 0x1c53bb6b
	idAttachments = 0x1941a469
	idChapters    = 0x1043a770
	idTags        = 0x1254c367
	idTrackEntry  = 0xae
	idTrackNumber = 0xd7
	idTrackUID    = 0x73c5
	idTrackType   = 0x83
	idCodecID     = 0x86
	idCRC         = 0xbf
	idVoid        = 0xec

	trackSubtitle = 0x11
	trackMetadata = 0x21
	opaqueCodec   = "M_F"

	maxMetadataBytes    = 1 << 20
	maxMetadataElements = 8192
	maxTopLevelElements = 64
	maxDocuments        = 16
	maxTrailingPadding  = 1024
	boundaryRegionSize  = 256 << 10
	maxBoundaryRegions  = 16
)

// ErrFormat identifies malformed or unsupported Matroska metadata. Errors
// from the source reader retain their own identity for callers that retry.
var ErrFormat = errors.New("cannot project Matroska metadata")

func formatError(msg string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrFormat, fmt.Sprintf(msg, args...))
}

type patch struct {
	offset int64
	size   int64
	data   []byte
}

func (p patch) end() int64 {
	return p.offset + p.size
}

// Projection contains immutable edits and can be reused by concurrent readers.
type Projection struct {
	patches []patch
}

// Apply overlays changes on bytes that the caller owns at file offset off.
// A nil projection leaves dst intact.
func (p *Projection) Apply(dst []byte, off int64) {
	if p == nil || len(dst) == 0 || off < 0 || off > math.MaxInt64-int64(len(dst)) {
		return
	}
	end := off + int64(len(dst))
	start := sort.Search(len(p.patches), func(i int) bool {
		return p.patches[i].end() > off
	})
	for _, edit := range p.patches[start:] {
		if edit.offset >= end {
			break
		}
		from := max(off, edit.offset)
		to := min(end, edit.end())
		out := dst[from-off : to-off]
		if skip := from - edit.offset; skip < int64(len(edit.data)) {
			out = out[copy(out, edit.data[skip:]):]
		}
		clear(out)
	}
}

type planner struct {
	reader              io.ReaderAt
	bytesLeft           int64
	elementsLeft        int
	boundaryRegions     map[int64]bool
	boundaryHeadersLeft int
	extended            bool
	onExtendedScan      func()
	clusterHeaders      clusterHeaders
	patches             []patch
}

// Plan reads container metadata and builds an overlay. Plan returns nil when
// no overlay is needed.
func Plan(r io.ReaderAt, size int64) (*Projection, error) {
	return PlanWithOptions(r, size, PlanOptions{})
}

// PlanOptions customizes observation of media layout discovery.
type PlanOptions struct {
	// OnExtendedScan runs once, before the planner starts an extended walk
	// of EBML headers. It runs synchronously on the caller's goroutine.
	OnExtendedScan func()
}

// PlanWithOptions builds the same overlay as Plan and reports an extended
// layout walk. A caller can cancel long work through its ReaderAt.
func PlanWithOptions(r io.ReaderAt, size int64, opts PlanOptions) (*Projection, error) {
	if size < 0 {
		return nil, formatError("negative file size")
	}
	if size < 4 {
		return nil, nil
	}
	var magic [4]byte
	if err := readAt(r, magic[:], 0); err != nil {
		return nil, err
	}
	if unsigned(magic[:]) != idEBML {
		return planMP4(r, size, magic, false)
	}
	p := planner{
		reader:              r,
		bytesLeft:           maxMetadataBytes,
		elementsLeft:        maxMetadataElements,
		boundaryRegions:     make(map[int64]bool),
		boundaryHeadersLeft: maxMetadataElements,
		onExtendedScan:      opts.OnExtendedScan,
	}
	afterDefiniteSegment := false
	for doc, off := 0, int64(0); off < size; doc++ {
		header, err := p.findElement(idEBML, off, size, afterDefiniteSegment)
		if err != nil {
			return nil, err
		}
		if header.id == 0 { // The file ended with top-level padding.
			break
		}
		if doc == maxDocuments {
			return nil, formatError("too many EBML documents")
		}
		docType, err := p.documentType(header)
		if err != nil {
			return nil, err
		}
		if docType != "matroska" {
			if doc == 0 {
				return nil, nil
			}
			return nil, formatError("subsequent EBML document is not Matroska")
		}

		segment, err := p.findElement(idSegment, header.end, size, false)
		if err != nil {
			return nil, err
		}
		if segment.id == 0 {
			return nil, formatError("missing Segment")
		}
		off, err = p.editSegment(segment)
		if err != nil {
			return nil, err
		}
		afterDefiniteSegment = !segment.unknown && off == segment.end
	}
	if len(p.patches) == 0 {
		return nil, nil
	}
	sort.Slice(p.patches, func(i, j int) bool {
		return p.patches[i].offset < p.patches[j].offset
	})
	return &Projection{patches: p.patches}, nil
}

func (p *planner) editSegment(segment element) (int64, error) {
	layout, err := p.segmentLayout(segment)
	if err != nil {
		return 0, err
	}
	if len(layout.tracks) == 0 {
		return 0, formatError("missing Tracks")
	}
	before := len(p.patches)
	for _, tracks := range layout.tracks {
		if err := p.editTracks(tracks); err != nil {
			return 0, err
		}
	}
	if len(p.patches) > before && layout.crc.id == idCRC {
		p.voidCRC(layout.crc)
	}
	return layout.end, nil
}

// walk visits immediate children only. Opaque payloads are skipped by size.
func (m *metadata) walk(parent element, visit func(element) error) error {
	if parent.unknown {
		return formatError("unknown size for metadata element %#x", parent.id)
	}
	for off := parent.payload; off < parent.end; {
		if m.indexScan {
			if !m.planner.extended {
				m.planner.checkQuickBoundaryBudget(off, parent.end)
			}
		} else {
			if m.planner.elementsLeft == 0 {
				return formatError("too many metadata elements")
			}
			m.planner.elementsLeft--
		}
		child, err := m.elementAt(off, parent.end)
		if err != nil {
			return err
		}
		if child.unknown {
			return formatError("unknown size for metadata element %#x", child.id)
		}
		if err := visit(child); err != nil {
			return err
		}
		off = child.end
	}
	return nil
}

func (p *planner) documentType(header element) (string, error) {
	meta := metadata{planner: p, end: header.end}
	var kind string
	err := meta.walk(header, func(child element) error {
		if child.id != idDocType {
			return nil
		}
		if kind != "" {
			return formatError("duplicate EBML DocType")
		}
		size := child.end - child.payload
		if size > 256 {
			return formatError("oversized EBML DocType")
		}
		b, err := meta.read(child.payload, int(size))
		if err != nil {
			return err
		}
		name, _, _ := bytes.Cut(b, []byte{0})
		kind = string(name)
		if kind == "" {
			return formatError("empty EBML DocType")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if kind == "" {
		return "", formatError("missing EBML DocType")
	}
	return kind, nil
}

func (p *planner) findElement(id uint32, off, size int64, afterDefiniteSegment bool) (element, error) {
	for n := 0; off < size; n++ {
		if n == maxTopLevelElements {
			return element{}, formatError("too many top-level Void elements")
		}
		e, err := p.topLevelElementAt(off, size, n == 0 && afterDefiniteSegment)
		if err != nil {
			return element{}, err
		}
		if e.id == id || e.id == 0 {
			return e, nil
		}
		if e.id != idVoid || e.unknown {
			return element{}, formatError("expected element %#x at offset %d", id, off)
		}
		off = e.end
	}
	return element{}, nil
}

// topLevelElementAt reuses the ordinary EBML header probe to recognize
// bounded raw padding immediately after a definite Segment.
func (p *planner) topLevelElementAt(off, size int64, afterDefiniteSegment bool) (element, error) {
	remaining := size - off
	if !afterDefiniteSegment || remaining > maxTrailingPadding {
		return elementAt(p.reader, off, size)
	}
	var tail [maxTrailingPadding]byte
	headerSize := min(maxElementHeader, remaining)
	if err := readAt(p.reader, tail[:headerSize], off); err != nil {
		return element{}, err
	}
	if tail[0] != 0 {
		if headerSize < 2 {
			return element{}, formatError("truncated element at offset %d", off)
		}
		return parseElement(tail[:headerSize], off, size)
	}
	if headerSize < remaining {
		if err := readAt(p.reader, tail[headerSize:remaining], off+headerSize); err != nil {
			return element{}, err
		}
	}
	for i, b := range tail[:remaining] {
		if b != 0 {
			return element{}, formatError("nonzero byte in trailing padding at offset %d", off+int64(i))
		}
	}
	return element{}, nil
}

type segmentLayout struct {
	end       int64
	tracks    []element
	head      element
	crc       element
	extraHead bool
}

func (l *segmentLayout) record(e element) error {
	switch e.id {
	case idCRC:
		return retainCRC(&l.crc, e)
	case idTracks:
		if len(l.tracks) == maxMetadataElements {
			return formatError("too many recurring Tracks elements")
		}
		l.tracks = append(l.tracks, e)
	}
	return nil
}

// segmentLayout finds all structurally reachable Tracks occurrences. For a
// definite Segment, its first SeekHead can identify the last relevant offset
// so ordinary indexed files need no walk across the media.
func (p *planner) segmentLayout(segment element) (segmentLayout, error) {
	layout := segmentLayout{end: segment.end}
	prefix := make(map[uint32]element)
	boundary, err := p.walkSegmentBoundaries(segment, segment.payload, func(e element) (bool, error) {
		if segment.unknown && (e.id == idEBML || e.id == idSegment) {
			return true, nil
		}
		if !segment.unknown && e.id == idCluster {
			return true, nil
		}
		if e.id == idSeekHead {
			if e.start == segment.payload ||
				(layout.crc.start == segment.payload && e.start == layout.crc.end) {
				layout.head = e
			} else {
				layout.extraHead = true
			}
		}
		if !segment.unknown && isChainedSeekTarget(e.id) {
			if _, duplicate := prefix[e.id]; duplicate {
				prefix[e.id] = element{}
			} else {
				prefix[e.id] = e
			}
		}
		return false, layout.record(e)
	})
	if err != nil {
		return segmentLayout{}, err
	}
	if segment.unknown && boundary.id != 0 {
		layout.end = boundary.start
		segment.end = boundary.start
	}

	positions, complete, err := p.indexedTracks(layout, segment, boundary, prefix)
	if err != nil {
		return segmentLayout{}, err
	}
	if boundary.id == 0 || segment.unknown {
		if len(positions) != 0 {
			return segmentLayout{}, formatError("indexed Tracks do not start at a Segment child boundary")
		}
		return layout, nil
	}
	last := int64(-1)
	for offset := range positions {
		last = max(last, offset)
	}
	if complete && last == -1 {
		return layout, nil
	}
	_, err = p.walkSegmentBoundaries(segment, boundary.start, func(e element) (bool, error) {
		if positions[e.start] {
			if e.id != idTracks || e.unknown {
				return false, formatError("indexed Tracks do not start at a Segment child boundary")
			}
			delete(positions, e.start)
		}
		return complete && e.start == last, layout.record(e)
	})
	if err != nil {
		return segmentLayout{}, err
	}
	if len(positions) != 0 {
		return segmentLayout{}, formatError("indexed Tracks do not start at a Segment child boundary")
	}
	return layout, nil
}

// indexedTracks uses the first SeekHead as the index for Tracks. A direct
// index that omits an observed Tracks declaration cannot bound discovery.
func (p *planner) indexedTracks(layout segmentLayout, segment, firstCluster element, prefix map[uint32]element) (map[int64]bool, bool, error) {
	if layout.head.id == 0 {
		return nil, false, nil
	}
	chainEligible := !segment.unknown && !firstCluster.unknown &&
		firstCluster.id == idCluster && !layout.extraHead &&
		len(layout.tracks) == 1 && prefix[idInfo].id == idInfo
	positions, link, err := p.seekTracks(layout.head, segment, chainEligible)
	if err != nil {
		return nil, false, err
	}
	if link != 0 {
		err := p.checkChainedIndex(link, segment, firstCluster, prefix)
		if err == nil {
			return nil, true, nil
		}
		if !errors.Is(err, ErrFormat) {
			return nil, false, err
		}
	}
	complete := len(positions) > 0
	for _, track := range layout.tracks {
		complete = complete && positions[track.start]
		delete(positions, track.start)
	}
	return positions, complete, nil
}

// walkSegmentBoundaries skips elements using their declared sizes. An
// unknown-size Cluster needs a walk of its own child envelopes.
func (p *planner) walkSegmentBoundaries(segment element, start int64, visit func(element) (bool, error)) (element, error) {
	for off := start; off < segment.end; {
		e, err := p.readSegmentBoundary(off, segment.end)
		if err != nil {
			return element{}, err
		}
		stop, err := visit(e)
		if stop || err != nil {
			return e, err
		}
		if !isSegmentChild(e.id) && e.id != idCRC && e.id != idVoid {
			return element{}, formatError("unexpected Segment child %#x when establishing metadata boundary", e.id)
		}
		switch {
		case e.id == idCluster && e.unknown:
			off, err = p.walkUnknownCluster(e.payload, segment.end)
			if err != nil {
				return element{}, err
			}
		case e.unknown:
			return element{}, formatError("unknown size for Segment child %#x", e.id)
		default:
			off = e.end
		}
	}
	return element{}, nil
}

func (p *planner) readSegmentBoundary(off, end int64) (element, error) {
	if !p.extended {
		p.checkQuickBoundaryBudget(off, end)
	}
	return elementAt(p.reader, off, end)
}

func (p *planner) checkQuickBoundaryBudget(off, end int64) {
	if p.boundaryHeadersLeft == 0 {
		p.startExtendedScan()
		return
	}
	p.boundaryHeadersLeft--
	// Count separated byte regions as well as element headers. Nearby
	// small Clusters cost little to probe; widely spaced headers make the
	// torrent reader fetch pieces far from the metadata.
	first := off / boundaryRegionSize
	last := (off + min(maxElementHeader, end-off) - 1) / boundaryRegionSize
	for region := first; region <= last; region++ {
		if !p.boundaryRegions[region] && len(p.boundaryRegions) == maxBoundaryRegions {
			p.startExtendedScan()
			return
		}
		p.boundaryRegions[region] = true
	}
}

func (p *planner) startExtendedScan() {
	if p.extended {
		return
	}
	p.extended = true
	p.boundaryRegions = nil
	if p.onExtendedScan != nil {
		p.onExtendedScan()
	}
}

func retainCRC(dst *element, e element) error {
	if dst.id != 0 || e.end-e.payload != 4 {
		return formatError("invalid or duplicate CRC-32 element")
	}
	*dst = e
	return nil
}

func (p *planner) voidCRC(e element) {
	// CRC-32 and Void IDs both occupy one byte. Its EBML size and payload
	// become padding, so the parent and all later offsets stay unchanged.
	p.patches = append(p.patches, patch{offset: e.start, size: 1, data: []byte{idVoid}})
}

func (p *planner) editTracks(tracks element) error {
	var crc element
	numbers := make(map[uint64]bool)
	meta := metadata{planner: p, end: tracks.end}
	before := len(p.patches)
	err := meta.walk(tracks, func(child element) error {
		switch child.id {
		case idCRC:
			return retainCRC(&crc, child)
		case idTrackEntry:
			return p.editTrack(&meta, child, numbers)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(numbers) == 0 {
		return formatError("empty Tracks")
	}
	if len(p.patches) > before && crc.id == idCRC {
		p.voidCRC(crc)
	}
	return nil
}

func (p *planner) editTrack(meta *metadata, track element, numbers map[uint64]bool) error {
	fields := make(map[uint32]element, 4)
	var crc element
	err := meta.walk(track, func(child element) error {
		switch child.id {
		case idCRC:
			return retainCRC(&crc, child)
		case idTrackNumber, idTrackUID, idTrackType, idCodecID:
			if _, found := fields[child.id]; found {
				return formatError("duplicate TrackEntry child %#x", child.id)
			}
			fields[child.id] = child
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The declarations must retain their original track numbers. Otherwise
	// demuxers encounter orphaned blocks while walking the unchanged Clusters.
	number, err := meta.uint(fields[idTrackNumber])
	if err != nil {
		return err
	}
	if number == 0 || numbers[number] {
		return formatError("invalid or duplicate TrackNumber %d", number)
	}
	numbers[number] = true
	uid, err := meta.uint(fields[idTrackUID])
	if err != nil {
		return err
	}
	if uid == 0 {
		return formatError("invalid TrackUID")
	}
	typ := fields[idTrackType]
	kind, err := meta.uint(typ)
	if err != nil {
		return err
	}
	codec := fields[idCodecID]
	if kind == 0 || codec.end == codec.payload {
		return formatError("missing TrackType or CodecID")
	}
	const legacyWebVTT = "D_WEBVTT/"
	codecSize := codec.end - codec.payload
	if kind == trackMetadata && codecSize >= int64(len(legacyWebVTT)) {
		prefix, err := meta.read(codec.payload, len(legacyWebVTT))
		if err != nil {
			return err
		}
		if string(prefix) == legacyWebVTT {
			kind = trackSubtitle
		}
	}
	if kind != trackSubtitle {
		return nil
	}
	if codecSize < int64(len(opaqueCodec)) {
		return formatError("subtitle CodecID is too short for the projection")
	}

	// M_F is a local opaque metadata mapping. There is no decoder for it.
	// Retaining the TrackEntry lets demuxers skip its blocks without changing
	// seek offsets. A NUL-padded EBML string preserves the CodecID extent.
	p.patches = append(p.patches,
		patch{offset: typ.end - 1, size: 1, data: []byte{trackMetadata}},
		patch{offset: codec.payload, size: codecSize, data: []byte(opaqueCodec)},
	)
	if crc.id == idCRC {
		p.voidCRC(crc)
	}
	return nil
}
