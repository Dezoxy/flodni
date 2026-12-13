package mkvfilter

import (
	"cmp"
	"slices"
)

const maxChainedSeekHead = 4 << 10

type seekFields struct {
	id       element
	position element
	extra    bool
}

func readSeek(meta *metadata, seek element) (seekFields, error) {
	var fields seekFields
	err := meta.walk(seek, func(child element) error {
		switch child.id {
		case idSeekID:
			if fields.id.id != 0 {
				return formatError("duplicate SeekID")
			}
			fields.id = child
		case idSeekPos:
			if fields.position.id != 0 {
				return formatError("duplicate SeekPosition")
			}
			fields.position = child
		default:
			fields.extra = true
		}
		return nil
	})
	return fields, err
}

func (p *planner) seekTracks(head, segment element, chainEligible bool) (map[int64]bool, uint64, error) {
	meta := metadata{planner: p, end: head.end, indexScan: true}
	tracks := make(map[int64]bool)
	var link uint64
	err := meta.walk(head, func(seek element) error {
		if seek.id != idSeek {
			return nil
		}
		fields, err := readSeek(&meta, seek)
		if err != nil {
			return err
		}
		if fields.id.end-fields.id.payload != 4 {
			return nil
		}
		targetID, err := meta.uint(fields.id)
		if err != nil {
			return err
		}
		if chainEligible && targetID == idSeekHead &&
			seek.start == head.payload && seek.end == head.end && !fields.extra {
			size := fields.position.end - fields.position.payload
			if size >= 1 && size <= 8 {
				link, err = meta.uint(fields.position)
				return err
			}
		}
		if targetID != idTracks {
			return nil
		}
		pos, err := meta.uint(fields.position)
		if err != nil {
			return err
		}
		if pos >= uint64(segment.end-segment.payload) {
			return formatError("indexed Tracks lie outside the Segment")
		}
		offset := segment.payload + int64(pos)
		if !tracks[offset] && len(tracks) == maxMetadataElements {
			return formatError("too many indexed Tracks elements")
		}
		tracks[offset] = true
		return nil
	})
	return tracks, link, err
}

func isChainedSeekTarget(id uint32) bool {
	switch id {
	case idInfo, idTracks, idCues, idAttachments, idChapters, idTags:
		return true
	default:
		return false
	}
}

// A leading SeekHead may point to a complete metadata index at the end of
// the Segment. Trust that index only for this bounded layout and use the
// structurally observed Tracks for edits.
func (p *planner) checkChainedIndex(pos uint64, segment, firstCluster element, prefix map[uint32]element) error {
	if pos >= uint64(segment.end-segment.payload) {
		return formatError("chained SeekHead lies outside the Segment")
	}
	offset := segment.payload + int64(pos)
	if offset < firstCluster.end || segment.end-offset > maxChainedSeekHead {
		return formatError("chained SeekHead is outside the bounded Segment suffix")
	}
	head, err := p.readSegmentBoundary(offset, segment.end)
	if err != nil {
		return err
	}
	if head.id != idSeekHead || head.unknown || head.end != segment.end {
		return formatError("expected a terminal SeekHead")
	}
	return p.checkTerminalSeekHead(head, segment, firstCluster, prefix)
}

func (p *planner) checkTerminalSeekHead(head, segment, firstCluster element, prefix map[uint32]element) error {
	meta := metadata{planner: p, end: head.end, indexScan: true}
	targets := make(map[uint32]element, len(prefix))
	var suffix []element
	err := meta.walk(head, func(seek element) error {
		targetID, offset, err := chainedSeekTarget(&meta, seek, segment.payload, head.start)
		if err != nil {
			return err
		}
		if _, duplicate := targets[targetID]; duplicate {
			return formatError("duplicate terminal Seek target %#x", targetID)
		}
		if offset >= firstCluster.end && segment.end-offset > maxMetadataBytes {
			return formatError("terminal Seek target lies outside the bounded Segment suffix")
		}
		target, err := p.checkSeekTarget(targetID, offset, head.start, firstCluster, prefix)
		if err != nil {
			return err
		}
		targets[targetID] = target
		if target.start >= firstCluster.end {
			suffix = append(suffix, target)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for id, observed := range prefix {
		if targets[id] != observed || observed.id == 0 {
			return formatError("terminal SeekHead does not cover observed metadata %#x", id)
		}
	}
	// The post-Cluster targets must lead directly to the terminal index.
	// An unindexed gap leaves the remainder of the layout ambiguous.
	if len(suffix) == 0 {
		return formatError("terminal SeekHead does not index a post-Cluster suffix")
	}
	slices.SortFunc(suffix, func(a, b element) int { return cmp.Compare(a.start, b.start) })
	end := head.start
	for _, target := range slices.Backward(suffix) {
		if target.end != end {
			return formatError("terminal Seek targets do not form a contiguous suffix")
		}
		end = target.start
	}
	return nil
}

func chainedSeekTarget(meta *metadata, seek element, base, end int64) (uint32, int64, error) {
	if seek.id != idSeek {
		return 0, 0, formatError("unexpected terminal SeekHead child %#x", seek.id)
	}
	fields, err := readSeek(meta, seek)
	if err != nil {
		return 0, 0, err
	}
	if fields.extra || fields.id.end-fields.id.payload != 4 {
		return 0, 0, formatError("invalid terminal Seek entry")
	}
	id, err := meta.uint(fields.id)
	if err != nil {
		return 0, 0, err
	}
	if !isChainedSeekTarget(uint32(id)) {
		return 0, 0, formatError("unsupported terminal Seek target %#x", id)
	}
	pos, err := meta.uint(fields.position)
	if err != nil {
		return 0, 0, err
	}
	if pos >= uint64(end-base) {
		return 0, 0, formatError("terminal Seek target lies outside indexed data")
	}
	return uint32(id), base + int64(pos), nil
}

func (p *planner) checkSeekTarget(id uint32, offset, end int64, firstCluster element, prefix map[uint32]element) (element, error) {
	if observed, ok := prefix[id]; ok {
		if observed.id != id || observed.start != offset {
			return element{}, formatError("terminal Seek target %#x does not match observed metadata", id)
		}
		return observed, nil
	}
	if offset < firstCluster.end {
		return element{}, formatError("terminal Seek target %#x overlaps the Segment prefix", id)
	}
	target, err := p.readSegmentBoundary(offset, end)
	if err != nil {
		return element{}, err
	}
	if target.id != id || target.unknown {
		return element{}, formatError("terminal Seek target %#x does not match its element", id)
	}
	return target, nil
}
