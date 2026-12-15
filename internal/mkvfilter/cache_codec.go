package mkvfilter

import "encoding/binary"

const (
	cachedEditBytes          = 13 // big-endian uint64 offset, uint32 extent, uint8 kind
	maxCachedProjectionEdits = 300
	maxCachedProjectionSpan  = 1 << 20

	cachedEditCRC       byte = 1
	cachedEditTrackType byte = 2
	cachedEditCodec     byte = 3
	cachedEditMP4Type   byte = 4
)

// EncodeCachedProjection encodes either Matroska or MP4 edits. An empty
// payload is a successful no-op. Large or unsupported plans can still be
// used by the caller for the current mount.
func EncodeCachedProjection(p *Projection, size int64) ([]byte, bool) {
	if size < 0 {
		return nil, false
	}
	if p == nil || len(p.patches) == 0 {
		return nil, true
	}
	if len(p.patches) > maxCachedProjectionEdits {
		return nil, false
	}
	data := make([]byte, 0, len(p.patches)*cachedEditBytes)
	var end, span int64
	var mp4 bool
	for _, edit := range p.patches {
		var kind byte
		switch {
		case len(edit.data) == 1 && edit.data[0] == idVoid:
			kind = cachedEditCRC
		case len(edit.data) == 1 && edit.data[0] == trackMetadata:
			kind = cachedEditTrackType
		case string(edit.data) == opaqueCodec:
			kind = cachedEditCodec
		case string(edit.data) == "free":
			kind = cachedEditMP4Type
		}
		if len(data) == 0 {
			mp4 = kind == cachedEditMP4Type
		}
		if mp4 != (kind == cachedEditMP4Type) || !validCachedEdit(edit.offset, edit.size, end, size, kind) || edit.size > maxCachedProjectionSpan-span {
			return nil, false
		}
		end, span = edit.end(), span+edit.size
		data = binary.BigEndian.AppendUint64(data, uint64(edit.offset))
		data = binary.BigEndian.AppendUint32(data, uint32(edit.size))
		data = append(data, kind)
	}
	return data, true
}

// DecodeCachedProjection validates a bounded payload before allocating edits.
// The caller validates the format version, identity and checksum first.
func DecodeCachedProjection(data []byte, size int64) (*Projection, bool) {
	return decodeCachedProjection(data, size, false)
}

// DecodeLegacyCachedProjection accepts only nonempty Matroska edits. A legacy
// empty payload cannot distinguish a verified no-op from an unrecognized MP4.
func DecodeLegacyCachedProjection(data []byte, size int64) (*Projection, bool) {
	return decodeCachedProjection(data, size, true)
}

func decodeCachedProjection(data []byte, size int64, legacy bool) (*Projection, bool) {
	if size < 0 || len(data)%cachedEditBytes != 0 || len(data) > maxCachedProjectionEdits*cachedEditBytes {
		return nil, false
	}
	if len(data) == 0 {
		return nil, !legacy
	}
	mp4 := data[cachedEditBytes-1] == cachedEditMP4Type
	if legacy && mp4 {
		return nil, false
	}
	var end, span int64
	for offset := 0; offset < len(data); offset += cachedEditBytes {
		start, length, kind := readCachedEdit(data[offset:])
		if mp4 != (kind == cachedEditMP4Type) || !validCachedEdit(start, length, end, size, kind) || length > maxCachedProjectionSpan-span {
			return nil, false
		}
		end, span = start+length, span+length
	}

	p := &Projection{patches: make([]patch, 0, len(data)/cachedEditBytes)}
	for offset := 0; offset < len(data); offset += cachedEditBytes {
		start, length, kind := readCachedEdit(data[offset:])
		var replacement []byte
		switch kind {
		case cachedEditCRC:
			replacement = []byte{idVoid}
		case cachedEditTrackType:
			replacement = []byte{trackMetadata}
		case cachedEditCodec:
			replacement = []byte(opaqueCodec)
		case cachedEditMP4Type:
			replacement = []byte("free")
		}
		p.patches = append(p.patches, patch{offset: start, size: length, data: replacement})
	}
	return p, true
}

func readCachedEdit(data []byte) (offset, length int64, kind byte) {
	return int64(binary.BigEndian.Uint64(data)), int64(binary.BigEndian.Uint32(data[8:])), data[12]
}

func validCachedEdit(offset, length, previousEnd, fileSize int64, kind byte) bool {
	// The first four file bytes are container metadata, never an edit. Using
	// subtraction for the bound also rejects offset+length overflow.
	if offset < 4 || offset < previousEnd || offset > fileSize || length > fileSize-offset {
		return false
	}
	switch kind {
	case cachedEditCRC, cachedEditTrackType:
		return length == 1
	case cachedEditCodec:
		return length >= int64(len(opaqueCodec))
	case cachedEditMP4Type:
		return length == 4
	default:
		return false
	}
}
