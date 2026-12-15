package mkvfilter

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ErrUnsupportedMP4 identifies a recognized MP4 whose layout cannot be
// projected safely. The original bytes remain usable.
var ErrUnsupportedMP4 = errors.New("cannot project MP4 metadata")

const (
	maxMP4Boxes       = 1024
	maxMP4Reads       = 2048
	maxMP4HeaderBytes = 64 << 10
	maxMP4FileType    = 256
	maxMP4Tracks      = 128
)

type mp4Box struct {
	kind                string
	start, payload, end int64
}

func (b mp4Box) size() int64 { return b.end - b.payload }

type mp4Parser struct {
	source            io.ReaderAt
	boxesLeft         int
	readsLeft         int
	bytesLeft         int
	hasVideo          bool
	requireClearVideo bool
}

func unsupportedMP4(reason string) error {
	return fmt.Errorf("%w: %s", ErrUnsupportedMP4, reason)
}

func (p *mp4Parser) read(buf []byte, off int64) error {
	if p.readsLeft == 0 || len(buf) > p.bytesLeft {
		return unsupportedMP4("header read limit")
	}
	p.readsLeft--
	p.bytesLeft -= len(buf)
	n, err := p.source.ReadAt(buf, off)
	if n == len(buf) && (err == nil || err == io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (p *mp4Parser) prefix(box mp4Box, buf []byte) error {
	if box.size() < int64(len(buf)) {
		return unsupportedMP4("short " + box.kind + " box")
	}
	return p.read(buf, box.payload)
}

func (p *mp4Parser) boxAt(off, end int64, topLevel bool) (mp4Box, error) {
	header := [8]byte{}
	if end-off < int64(len(header)) {
		return mp4Box{}, unsupportedMP4("truncated box header")
	}
	if err := p.read(header[:], off); err != nil {
		return mp4Box{}, err
	}
	return p.boxHeader(header, off, end, topLevel)
}

func (p *mp4Parser) boxHeader(header [8]byte, off, end int64, topLevel bool) (mp4Box, error) {
	if p.boxesLeft == 0 {
		return mp4Box{}, unsupportedMP4("box count limit")
	}
	p.boxesLeft--
	width, length := int64(8), uint64(binary.BigEndian.Uint32(header[:4]))
	kind := string(header[4:])
	switch length {
	case 0:
		// Only terminal media/padding may extend to EOF. Whole-file
		// walking will still require a preceding well-formed moov.
		if !topLevel || kind != "mdat" && kind != "free" {
			return mp4Box{}, unsupportedMP4("open-ended metadata box")
		}
		length = uint64(end - off)
	case 1:
		if end-off < 16 {
			return mp4Box{}, unsupportedMP4("truncated large-size box header")
		}
		var large [8]byte
		if err := p.read(large[:], off+8); err != nil {
			return mp4Box{}, err
		}
		width, length = 16, binary.BigEndian.Uint64(large[:])
	}
	if length < uint64(width) || length > uint64(end-off) {
		return mp4Box{}, unsupportedMP4("box extends outside its parent")
	}
	return mp4Box{kind: kind, start: off, payload: off + width, end: off + int64(length)}, nil
}

func (p *mp4Parser) walk(parent mp4Box, skip int64, visit func(mp4Box) error) error {
	for off := parent.payload + skip; off < parent.end; {
		box, err := p.boxAt(off, parent.end, parent.kind == "")
		if err != nil {
			return err
		}
		switch box.kind {
		case "moof", "mvex", "mfra", "styp", "cmov", "rmra", "uuid", "trgr",
			"pssh", "ipro", "sinf", "schm", "schi", "tenc", "senc", "saiz", "saio",
			"encv", "enca", "enct", "encs", "encm", "encb", "drms", "drmi":
			return unsupportedMP4("unsupported " + box.kind + " layout")
		}
		if !mp4BoxPlacement(box.kind, parent.kind) {
			return unsupportedMP4("misplaced " + box.kind + " box")
		}
		if err := visit(box); err != nil {
			return err
		}
		off = box.end
	}
	return nil
}

// A known structural declaration in an unexpected container is ambiguous.
func mp4BoxPlacement(kind, parent string) bool {
	switch kind {
	case "ftyp", "moov", "mdat":
		return parent == ""
	case "mvhd", "trak":
		return parent == "moov"
	case "tkhd", "mdia", "tref":
		return parent == "trak"
	case "mdhd", "minf":
		return parent == "mdia"
	case "hdlr":
		return parent == "mdia" || parent == "minf"
	case "dinf", "stbl":
		return parent == "minf"
	case "dref":
		return parent == "dinf"
	case "stsd", "stts", "stsc", "stsz", "stz2", "stco", "co64", "sgpd", "sbgp":
		return parent == "stbl"
	case "ftab":
		return parent == "tx3g"
	}
	return true
}

func (p *mp4Parser) fields(parent mp4Box, required []string, optional ...string) (map[string]mp4Box, error) {
	fields := make(map[string]mp4Box, len(required)+len(optional))
	for _, name := range required {
		fields[name] = mp4Box{}
	}
	for _, name := range optional {
		fields[name] = mp4Box{}
	}
	err := p.walk(parent, 0, func(box mp4Box) error {
		if previous, relevant := fields[box.kind]; relevant {
			if previous.kind != "" {
				return unsupportedMP4("duplicate " + box.kind + " box")
			}
			fields[box.kind] = box
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, name := range required {
		if fields[name].kind == "" {
			return nil, unsupportedMP4("missing " + name + " box")
		}
	}
	return fields, nil
}

func planMP4(r io.ReaderAt, size int64, first [4]byte, requireConventional bool) (*Projection, error) {
	if size < 8 {
		return nil, nil
	}
	p := mp4Parser{
		source: r, boxesLeft: maxMP4Boxes, readsLeft: maxMP4Reads - 1, bytesLeft: maxMP4HeaderBytes - len(first),
		requireClearVideo: requireConventional,
	}
	var header [8]byte
	copy(header[:4], first[:])
	if err := p.read(header[4:], 4); err != nil {
		return nil, err
	}
	if string(header[4:]) != "ftyp" {
		return nil, nil
	}
	fileType, err := p.boxHeader(header, 0, size, true)
	if err != nil {
		return nil, err
	}
	if fileType.size() < 8 || fileType.size() > maxMP4FileType || fileType.size()%4 != 0 {
		return nil, unsupportedMP4("invalid ftyp box")
	}
	var brands [maxMP4FileType]byte
	if err := p.prefix(fileType, brands[:fileType.size()]); err != nil {
		return nil, err
	}
	if !conventionalMP4Brand(string(brands[:4])) {
		if requireConventional {
			return nil, unsupportedMP4("nonconventional major brand")
		}
		for off := int64(8); off < fileType.size(); off += 4 {
			if conventionalMP4Brand(string(brands[off : off+4])) {
				return nil, unsupportedMP4("nonconventional major brand")
			}
		}
		switch string(brands[:4]) {
		case "dash", "cmfc", "cmfs", "cmfl", "msdh", "msix":
			return nil, unsupportedMP4("segmented major brand")
		}
		return nil, nil
	}

	var movie mp4Box
	var media bool
	err = p.walk(mp4Box{payload: fileType.end, end: size}, 0, func(box mp4Box) error {
		switch box.kind {
		case "ftyp":
			return unsupportedMP4("duplicate ftyp box")
		case "moov":
			if movie.kind != "" {
				return unsupportedMP4("duplicate moov box")
			}
			movie = box
		case "mdat":
			media = media || box.size() > 0
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if movie.kind == "" || !media {
		return nil, unsupportedMP4("missing movie index or media")
	}
	projection, err := p.movie(movie)
	if err == nil && requireConventional && !p.hasVideo {
		return nil, unsupportedMP4("missing video track")
	}
	return projection, err
}

func conventionalMP4Brand(brand string) bool {
	switch brand {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9",
		"mp41", "mp42", "avc1", "M4V ", "M4A ", "MSNV":
		return true
	}
	return false
}

// versionedHeader reads the fixed prefix through the ID or timescale.
// Version 1 uses wider creation, modification and duration fields.
func (p *mp4Parser) versionedHeader(box mp4Box, size int64, flags uint32) (uint32, error) {
	var data [24]byte
	if err := p.prefix(box, data[:]); err != nil {
		return 0, err
	}
	full := binary.BigEndian.Uint32(data[:4])
	offset := 12
	switch data[0] {
	case 0:
	case 1:
		size += 12
		offset = 20
	default:
		return 0, unsupportedMP4("unsupported " + box.kind + " version")
	}
	id := binary.BigEndian.Uint32(data[offset:])
	if box.size() != size || full&0xffffff&^flags != 0 || id == 0 {
		return 0, unsupportedMP4("invalid " + box.kind + " box")
	}
	return id, nil
}

type mp4TrackKind uint8

const (
	mp4Ordinary mp4TrackKind = iota
	mp4AV
	mp4TimedText
	mp4LegacyText
)

type mp4Reference struct {
	id      uint32
	chapter bool
}

type mp4Track struct {
	id   uint32
	kind mp4TrackKind
	refs []mp4Reference
	box  mp4Box
}

func (p *mp4Parser) movie(movie mp4Box) (*Projection, error) {
	ids := make(map[uint32]mp4TrackKind)
	chapters := make(map[uint32]bool)
	avChapters := make(map[uint32]bool)
	referenced := make(map[uint32]bool)
	var tracks []mp4Track
	movieHeader := false
	err := p.walk(movie, 0, func(box mp4Box) error {
		switch box.kind {
		case "mvhd":
			if movieHeader {
				return unsupportedMP4("duplicate mvhd box")
			}
			movieHeader = true
			_, err := p.versionedHeader(box, 100, 0)
			return err
		case "trak":
			if len(tracks) == maxMP4Tracks {
				return unsupportedMP4("track count limit")
			}
			track, err := p.track(box)
			if err != nil {
				return err
			}
			if _, duplicate := ids[track.id]; duplicate {
				return unsupportedMP4("duplicate track ID")
			}
			ids[track.id] = track.kind
			for _, ref := range track.refs {
				if ref.chapter {
					chapters[ref.id] = true
					if track.kind == mp4AV {
						avChapters[ref.id] = true
					}
				} else {
					referenced[ref.id] = true
				}
			}
			tracks = append(tracks, track)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !movieHeader || len(tracks) == 0 {
		return nil, unsupportedMP4("missing movie header or tracks")
	}
	for id := range referenced {
		if _, exists := ids[id]; !exists {
			return nil, unsupportedMP4("missing referenced track")
		}
	}
	for id := range chapters {
		if kind := ids[id]; kind != mp4LegacyText && kind != mp4TimedText {
			return nil, unsupportedMP4("missing or unrecognized chapter track")
		}
	}
	var edits []patch
	for _, track := range tracks {
		if track.kind != mp4LegacyText && track.kind != mp4TimedText {
			continue
		}
		if referenced[track.id] {
			return nil, unsupportedMP4("ambiguous referenced text track")
		}
		if chapters[track.id] {
			continue
		}
		if track.kind == mp4LegacyText {
			return nil, unsupportedMP4("unsupported selectable text track")
		}
		// FFmpeg can put a chapter link on each track. A subtitle
		// declaration can go only if surviving audio or video also links
		// to the same validated chapter.
		for _, ref := range track.refs {
			if !ref.chapter || !avChapters[ref.id] {
				return nil, unsupportedMP4("removing text would lose a track reference")
			}
		}
		edits = append(edits, patch{offset: track.box.start + 4, size: 4, data: []byte("free")})
	}
	if len(edits) == 0 {
		return nil, nil
	}
	return &Projection{patches: edits}, nil
}

func (p *mp4Parser) track(box mp4Box) (mp4Track, error) {
	fields, err := p.fields(box, []string{"tkhd", "mdia"}, "tref")
	if err != nil {
		return mp4Track{}, err
	}
	id, err := p.versionedHeader(fields["tkhd"], 84, 15)
	if err != nil {
		return mp4Track{}, err
	}
	track := mp4Track{id: id, box: box}
	refs := fields["tref"]
	if refs.kind != "" {
		track.refs, err = p.trackReferences(refs, id)
		if err != nil {
			return mp4Track{}, err
		}
	}
	track.kind, err = p.media(fields["mdia"])
	return track, err
}

func (p *mp4Parser) trackReferences(parent mp4Box, source uint32) ([]mp4Reference, error) {
	var ids []mp4Reference
	kinds := make(map[string]bool)
	err := p.walk(parent, 0, func(box mp4Box) error {
		if kinds[box.kind] || box.size() == 0 || box.size()%4 != 0 || box.size()/4 > int64(maxMP4Tracks-len(ids)) {
			return unsupportedMP4("invalid track references")
		}
		kinds[box.kind] = true
		var data [4 * maxMP4Tracks]byte
		if err := p.prefix(box, data[:box.size()]); err != nil {
			return err
		}
		targets := make(map[uint32]bool)
		for off := int64(0); off < box.size(); off += 4 {
			id := binary.BigEndian.Uint32(data[off:])
			if id == 0 || id == source || targets[id] {
				return unsupportedMP4("invalid referenced track ID")
			}
			targets[id] = true
			ids = append(ids, mp4Reference{id: id, chapter: box.kind == "chap"})
		}
		return nil
	})
	if err == nil && len(ids) == 0 {
		err = unsupportedMP4("empty tref box")
	}
	return ids, err
}
