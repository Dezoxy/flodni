package mkvfilter

import (
	"bytes"
	"io"
)

// VerifyPlainMatroskaPrefix examines the track metadata before the first
// Cluster. The caller supplies only bytes it can already verify.
func VerifyPlainMatroskaPrefix(prefix []byte, size int64) error {
	p := planner{reader: bytes.NewReader(prefix), bytesLeft: maxMetadataBytes, elementsLeft: maxMetadataElements}
	header, err := p.findElement(idEBML, 0, size, false)
	if err != nil {
		return err
	}
	if header.id != idEBML || header.unknown {
		return formatError("invalid EBML header")
	}
	docType, err := p.documentType(header)
	if err != nil {
		return err
	}
	if docType != "matroska" {
		return formatError("expected Matroska")
	}
	segment, err := p.findElement(idSegment, header.end, size, false)
	if err != nil {
		return err
	}
	if segment.id != idSegment {
		return formatError("missing Segment")
	}
	haveTracks := false
	for off, count := segment.payload, 0; off < segment.end && count < maxMetadataElements; count++ {
		if off >= int64(len(prefix)) {
			return formatError("unverified initial track metadata")
		}
		stop := min(off+maxElementHeader, int64(len(prefix)), segment.end)
		e, err := parseElement(prefix[off:stop], off, segment.end)
		if err != nil {
			return err
		}
		if e.id == idCluster && haveTracks {
			return nil
		}
		if e.unknown || e.id == idEBML || e.id == idSegment || e.id == idCluster {
			return formatError("unverified initial track metadata")
		}
		if e.id == idTracks {
			if haveTracks || e.end > int64(len(prefix)) {
				return formatError("ambiguous or incomplete Tracks")
			}
			if err := p.verifyPlainTracks(e); err != nil {
				return err
			}
			haveTracks = true
		}
		off = e.end
	}
	return formatError("missing initial video or Cluster")
}

func (p *planner) verifyPlainTracks(tracks element) error {
	const idContentEncodings = 0x6d80
	meta := metadata{planner: p, end: tracks.end}
	haveVideo := false
	err := meta.walk(tracks, func(track element) error {
		if track.id != idTrackEntry {
			return nil
		}
		var kind, codec element
		if err := meta.walk(track, func(child element) error {
			switch child.id {
			case idContentEncodings:
				return formatError("unsupported TrackEntry content encoding")
			case idTrackType:
				if kind.id != 0 {
					return formatError("duplicate TrackType")
				}
				kind = child
			case idCodecID:
				if codec.id != 0 {
					return formatError("duplicate CodecID")
				}
				codec = child
			}
			return nil
		}); err != nil {
			return err
		}
		typ, err := meta.uint(kind)
		if err != nil || typ == 0 || codec.end-codec.payload <= 2 {
			return formatError("invalid TrackType or CodecID")
		}
		if typ == 1 {
			prefix, err := meta.read(codec.payload, 2)
			if err != nil {
				return err
			}
			haveVideo = haveVideo || string(prefix) == "V_"
		}
		return nil
	})
	if err == nil && !haveVideo {
		return formatError("missing initial video track")
	}
	return err
}

// VerifyPlainMP4 requires a conventional, self-contained file with readable
// metadata. Reuse the MP4 walk that refuses protected samples and metadata.
func VerifyPlainMP4(r io.ReaderAt, size int64) error {
	var header [8]byte
	if size < int64(len(header)) {
		return unsupportedMP4("short file type")
	}
	if err := readAt(r, header[:], 0); err != nil {
		return err
	}
	if string(header[4:]) != "ftyp" {
		return unsupportedMP4("missing file type")
	}
	_, err := planMP4(r, size, [4]byte(header[:4]), true)
	return err
}
