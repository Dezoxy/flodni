package mkvfilter

import (
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	idTimestampScale = 0x2ad7b1
	idDuration       = 0x4489
	idTrackName      = 0x536e
	idEnabled        = 0xb9
	idTag            = 0x7373
	idTargets        = 0x63c0
	idTagTrackUID    = 0x63c5
	idSimpleTag      = 0x67c8
	idTagName        = 0x45a3
	idTagString      = 0x4487
)

// ShortMatroskaVideo looks for a large discrepancy in declared durations.
// The reader must expose only verified bytes, returning EOF in any gap.
// This advisory check never changes the media or decides whether it can play.
func ShortMatroskaVideo(r io.ReaderAt, size int64) bool {
	p := planner{reader: r, bytesLeft: maxMetadataBytes, elementsLeft: maxMetadataElements}
	header, err := p.findElement(idEBML, 0, size, false)
	if err != nil || header.id != idEBML {
		return false
	}
	if name, err := p.documentType(header); err != nil || name != "matroska" {
		return false
	}
	segment, err := p.findElement(idSegment, header.end, size, false)
	if err != nil || segment.id != idSegment || segment.unknown || segment.end != size {
		return false
	}
	layout, ok := p.durationLayout(segment)
	if !ok {
		return false
	}
	tracks := make(map[uint64]*durationTrack)
	video, ok := durationTracks(&metadata{planner: &p, end: layout[idTracks].end}, layout[idTracks], tracks)
	if !ok || !durationTags(&metadata{planner: &p, end: layout[idTags].end}, layout[idTags], tracks) ||
		video.duration <= 0 || video.duration > time.Minute || video.still {
		return false
	}
	container, ok := segmentSeconds(&metadata{planner: &p, end: layout[idInfo].end}, layout[idInfo])
	if !ok || container > 0 && container < video.duration.Seconds() {
		return false
	}
	var longest time.Duration
	for _, track := range tracks {
		if track.audio {
			longest = max(longest, track.duration)
		}
	}
	// A short Segment contradicting a long audio tag is inconclusive.
	return container >= 600 || container == 0 && longest >= 10*time.Minute
}

// Follow known Segment child boundaries. Only a verified SeekHead can
// bridge missing Cluster headers to Tags, never a scan for magic bytes.
func (p *planner) durationLayout(segment element) (map[uint32]element, bool) {
	found := make(map[uint32]element)
	index := make(map[uint32]int64)
	cluster := false
	for off, n := segment.payload, 0; off < segment.end; n++ {
		if n >= maxTopLevelElements {
			return nil, false
		}
		e, err := elementAt(p.reader, off, segment.end)
		if errors.Is(err, io.EOF) && cluster && index[idTags] > off && found[idTags].id == 0 {
			e, err = elementAt(p.reader, index[idTags], segment.end)
			if e.id != idTags {
				return nil, false
			}
		}
		if err != nil || e.unknown {
			return nil, false
		}
		switch e.id {
		case idSeekHead, idTracks, idTags, idInfo:
			if found[e.id].id != 0 || e.end-e.payload > maxMetadataBytes {
				return nil, false
			}
			found[e.id] = e
			if e.id == idSeekHead {
				m := metadata{planner: p, end: e.end}
				if cluster || m.walk(e, func(seek element) error {
					if seek.id == idCRC || seek.id == idVoid {
						return nil
					}
					id, pos, err := chainedSeekTarget(&m, seek, segment.payload, segment.end)
					if err != nil || index[id] != 0 {
						return ErrFormat
					}
					index[id] = pos
					return nil
				}) != nil {
					return nil, false
				}
			}
		case idCluster:
			if found[idTracks].id == 0 {
				return nil, false
			}
			cluster = true
		case idVoid, idCRC, idAttachments, idChapters, idCues:
		default:
			return nil, false
		}
		off = e.end
	}
	for _, id := range []uint32{idTracks, idTags, idInfo} {
		if index[id] != 0 && index[id] != found[id].start {
			return nil, false
		}
	}
	return found, cluster && found[idTags].id != 0
}

func (m *metadata) durationFields(parent element, ids ...uint32) (map[uint32]element, error) {
	fields := make(map[uint32]element)
	err := m.walk(parent, func(e element) error {
		if slices.Contains(ids, e.id) {
			if fields[e.id].id != 0 {
				return ErrFormat
			}
			fields[e.id] = e
		}
		return nil
	})
	return fields, err
}

func (m *metadata) durationText(e element) (string, error) {
	n := e.end - e.payload
	if n <= 0 || n > 256 {
		return "", ErrFormat
	}
	b, err := m.read(e.payload, int(n))
	return strings.TrimRight(string(b), "\x00"), err
}

type durationTrack struct {
	audio    bool
	still    bool
	duration time.Duration
}

func durationTracks(m *metadata, parent element, tracks map[uint64]*durationTrack) (*durationTrack, bool) {
	var video *durationTrack
	numbers := make(map[uint64]bool)
	err := m.walk(parent, func(e element) error {
		if e.id != idTrackEntry {
			return nil
		}
		fields, err := m.durationFields(e, idTrackNumber, idTrackUID, idTrackType, idCodecID, idTrackName, idEnabled)
		if err != nil {
			return err
		}
		uid, err := m.uint(fields[idTrackUID])
		if err != nil || uid == 0 || tracks[uid] != nil {
			return ErrFormat
		}
		number, err := m.uint(fields[idTrackNumber])
		if err != nil || number == 0 || numbers[number] {
			return ErrFormat
		}
		numbers[number] = true
		kind, err := m.uint(fields[idTrackType])
		if err != nil || kind == 0 {
			return ErrFormat
		}
		track := &durationTrack{}
		tracks[uid] = track
		if kind != 1 && kind != 2 {
			return nil
		}
		if flag := fields[idEnabled]; flag.id != 0 {
			if value, err := m.uint(flag); err != nil || value != 1 {
				return ErrFormat
			}
		}
		codec, err := m.durationText(fields[idCodecID])
		if err != nil {
			return err
		}
		if kind == 2 {
			track.audio = strings.HasPrefix(codec, "A_") && len(codec) > 2
			return nil
		}
		if video != nil {
			return ErrFormat
		}
		// Still-image codecs and unrecognized video formats are inconclusive.
		switch codec {
		case "V_MPEG4/ISO/AVC", "V_MPEGH/ISO/HEVC", "V_AV1", "V_VP8", "V_VP9", "V_MPEG2":
		default:
			return ErrFormat
		}
		if title := fields[idTrackName]; title.id != 0 {
			name, err := m.durationText(title)
			if err != nil {
				return err
			}
			name = strings.ToLower(name)
			for _, label := range []string{"cover", "poster", "thumbnail", "still", "album art"} {
				if strings.Contains(name, label) {
					return ErrFormat
				}
			}
		}
		video = track
		return nil
	})
	return video, err == nil && video != nil
}

func durationTags(m *metadata, parent element, tracks map[uint64]*durationTrack) bool {
	return m.walk(parent, func(tag element) error {
		if tag.id != idTag {
			return nil
		}
		fields, err := m.durationFields(tag, idTargets)
		if err != nil {
			return err
		}
		// Only a single, explicit track target counts. Chapter, edition and
		// attachment targets cannot establish the duration of a video track.
		target, err := m.durationFields(fields[idTargets], idTagTrackUID, 0x63c4, 0x63c9, 0x63c6)
		if err != nil {
			return err
		}
		if len(target) != 1 || target[idTagTrackUID].id == 0 {
			return nil
		}
		uid, err := m.uint(target[idTagTrackUID])
		if err != nil {
			return err
		}
		track := tracks[uid]
		if track == nil {
			return nil
		}
		return m.walk(tag, func(simple element) error {
			if simple.id != idSimpleTag {
				return nil
			}
			pair, err := m.durationFields(simple, idTagName, idTagString)
			if err != nil {
				return err
			}
			name, err := m.durationText(pair[idTagName])
			if err != nil {
				return err
			}
			if name != "DURATION" && name != "NUMBER_OF_FRAMES" {
				return nil
			}
			value, err := m.durationText(pair[idTagString])
			if err != nil {
				return err
			}
			if name == "NUMBER_OF_FRAMES" {
				n, err := strconv.ParseUint(value, 10, 64)
				if err != nil || n <= 1 {
					track.still = true
				}
				return nil
			}
			// Accept HH:MM:SS with at most nanosecond precision. time.Parse
			// otherwise silently truncates extra fractional digits.
			if track.duration != 0 || len(value) < 8 || len(value) > 18 || value[2] != ':' || len(value) > 8 && value[8] != '.' {
				return ErrFormat
			}
			t, err := time.Parse("15:04:05", value)
			if err != nil {
				return ErrFormat
			}
			track.duration = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond())
			if track.duration <= 0 {
				return ErrFormat
			}
			return nil
		})
	}) == nil
}

func segmentSeconds(m *metadata, info element) (float64, bool) {
	fields, err := m.durationFields(info, idTimestampScale, idDuration)
	if err != nil {
		return 0, false
	}
	scale := uint64(1000000)
	if f := fields[idTimestampScale]; f.id != 0 {
		scale, err = m.uint(f)
		if err != nil || scale == 0 {
			return 0, false
		}
	}
	e := fields[idDuration]
	if e.id == 0 {
		return 0, true
	}
	bits, err := m.uint(e)
	if err != nil {
		return 0, false
	}
	var ticks float64
	switch e.end - e.payload {
	case 4:
		ticks = float64(math.Float32frombits(uint32(bits)))
	case 8:
		ticks = math.Float64frombits(bits)
	default:
		return 0, false
	}
	seconds := ticks * float64(scale) / 1e9
	return seconds, seconds > 0 && !math.IsInf(seconds, 0)
}
