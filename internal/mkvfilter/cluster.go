package mkvfilter

import "io"

const (
	idTimestamp      = 0xe7
	idClusterPos     = 0xa7
	idPrevSize       = 0xab
	idSimpleBlock    = 0xa3
	idBlockGroup     = 0xa0
	idSilentTracks   = 0x5854 // Legacy Matroska Cluster child.
	idEncryptedBlock = 0xaf   // Legacy Matroska Cluster child.

	clusterHeaderBufferSize = 16 << 10
)

func isSegmentChild(id uint32) bool {
	switch id {
	case idSeekHead, idInfo, idCluster, idTracks, idCues, idAttachments, idChapters, idTags:
		return true
	default:
		return false
	}
}

// An unknown-size Cluster ends at the next valid Segment sibling or root
// element, or at the end of its parent. Global CRC-32 and Void elements
// belong to the Cluster. Child payload lengths are authoritative, so bytes
// that look like element IDs inside a media frame cannot end the Cluster.
func (p *planner) walkUnknownCluster(off, end int64) (int64, error) {
	p.startExtendedScan()
	timestamp := false
	for off < end {
		e, err := p.clusterHeaders.at(p.reader, off, end)
		if err != nil {
			return 0, err
		}
		if e.id == idEBML || e.id == idSegment || isSegmentChild(e.id) {
			break
		}
		if e.unknown {
			return 0, formatError("unknown size for Cluster child %#x", e.id)
		}
		switch e.id {
		case idTimestamp:
			if timestamp || e.end-e.payload > 8 {
				return 0, formatError("invalid or duplicate Cluster timestamp")
			}
			timestamp = true
		case idClusterPos, idPrevSize, idSimpleBlock, idBlockGroup, idSilentTracks, idEncryptedBlock, idCRC, idVoid:
		default:
			return 0, formatError("unexpected Cluster child %#x", e.id)
		}
		off = e.end
	}
	if !timestamp {
		return 0, formatError("missing Cluster timestamp")
	}
	return off, nil
}

// clusterHeaders buffers adjacent child headers of unknown-size Clusters. It
// never searches that buffer for IDs. A large block is skipped by moving to
// its declared end, even when that offset lies beyond the current buffer.
type clusterHeaders struct {
	offset int64
	bytes  []byte
}

func (h *clusterHeaders) at(r io.ReaderAt, off, end int64) (element, error) {
	n := min(maxElementHeader, end-off)
	if n < 2 {
		return element{}, formatError("truncated element at offset %d", off)
	}
	skip := off - h.offset
	if skip < 0 || skip > int64(len(h.bytes))-n {
		window := min(clusterHeaderBufferSize, end-off)
		if cap(h.bytes) == 0 {
			h.bytes = make([]byte, 0, clusterHeaderBufferSize)
		}
		h.bytes = h.bytes[:window]
		if err := readAt(r, h.bytes, off); err != nil {
			return element{}, err
		}
		h.offset = off
		skip = 0
	}
	return parseElement(h.bytes[skip:skip+n], off, end)
}
