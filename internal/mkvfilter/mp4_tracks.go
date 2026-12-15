package mkvfilter

import "encoding/binary"

func (p *mp4Parser) media(box mp4Box) (mp4TrackKind, error) {
	fields, err := p.fields(box, []string{"mdhd", "hdlr", "minf"})
	if err != nil {
		return mp4Ordinary, err
	}
	if _, err := p.versionedHeader(fields["mdhd"], 24, 0); err != nil {
		return mp4Ordinary, err
	}
	var handler [24]byte
	if err := p.prefix(fields["hdlr"], handler[:]); err != nil {
		return mp4Ordinary, err
	}
	if binary.BigEndian.Uint32(handler[:4]) != 0 || binary.BigEndian.Uint32(handler[8:12]) == 0 {
		return mp4Ordinary, unsupportedMP4("invalid media handler")
	}
	kind := string(handler[8:12])
	info, err := p.fields(fields["minf"], []string{"dinf", "stbl"}, "vmhd", "smhd", "hmhd", "nmhd", "sthd", "gmhd")
	if err != nil {
		return mp4Ordinary, err
	}
	references, err := p.dataReferences(info["dinf"])
	if err != nil {
		return mp4Ordinary, err
	}
	track, err := p.sampleTable(info["stbl"], kind, references)
	if err != nil {
		return mp4Ordinary, err
	}
	if track == mp4TimedText {
		// Conventional MP4 timed text uses the null or subtitle media
		// header. Audio, video and QuickTime generic headers are ambiguous here.
		null, sub := info["nmhd"], info["sthd"]
		if (null.kind != "") == (sub.kind != "") || info["vmhd"].kind != "" ||
			info["smhd"].kind != "" || info["hmhd"].kind != "" || info["gmhd"].kind != "" {
			return mp4Ordinary, unsupportedMP4("ambiguous timed-text media header")
		}
		header := null
		if header.kind == "" {
			header = sub
		}
		var fullBox [4]byte
		if err := p.prefix(header, fullBox[:]); err != nil {
			return mp4Ordinary, err
		}
		if header.size() != 4 || binary.BigEndian.Uint32(fullBox[:]) != 0 {
			return mp4Ordinary, unsupportedMP4("invalid timed-text media header")
		}
	}
	if track == mp4Ordinary && (kind == "vide" || kind == "soun") {
		track = mp4AV
		p.hasVideo = p.hasVideo || kind == "vide"
	}
	return track, nil
}

func (p *mp4Parser) entryCount(box mp4Box) (uint32, error) {
	var header [8]byte
	if err := p.prefix(box, header[:]); err != nil {
		return 0, err
	}
	if binary.BigEndian.Uint32(header[:4]) != 0 {
		return 0, unsupportedMP4("invalid " + box.kind + " version or flags")
	}
	return binary.BigEndian.Uint32(header[4:]), nil
}

func (p *mp4Parser) dataReferences(info mp4Box) (uint32, error) {
	fields, err := p.fields(info, []string{"dref"})
	if err != nil {
		return 0, err
	}
	dref := fields["dref"]
	count, err := p.entryCount(dref)
	if err != nil {
		return 0, err
	}
	if count == 0 || count > maxMP4Boxes {
		return 0, unsupportedMP4("invalid data reference count")
	}
	var seen uint32
	err = p.walk(dref, 8, func(entry mp4Box) error {
		if entry.kind != "url " || entry.size() != 4 {
			return unsupportedMP4("external or unknown data reference")
		}
		var flags [4]byte
		if err := p.prefix(entry, flags[:]); err != nil {
			return err
		}
		if binary.BigEndian.Uint32(flags[:]) != 1 {
			return unsupportedMP4("external data reference")
		}
		seen++
		return nil
	})
	if err == nil && seen != count {
		err = unsupportedMP4("data reference count mismatch")
	}
	return count, err
}

func (p *mp4Parser) sampleTable(table mp4Box, handler string, references uint32) (mp4TrackKind, error) {
	fields, err := p.fields(table, []string{"stsd", "stts", "stsc"}, "stsz", "stz2", "stco", "co64", "sgpd", "sbgp")
	if err != nil {
		return mp4Ordinary, err
	}
	offsets, sizes := fields["stco"], fields["stsz"]
	if (offsets.kind != "") == (fields["co64"].kind != "") ||
		(sizes.kind != "") == (fields["stz2"].kind != "") {
		return mp4Ordinary, unsupportedMP4("missing or ambiguous sample tables")
	}
	offsetWidth := uint64(4)
	if offsets.kind == "" {
		offsets, offsetWidth = fields["co64"], 8
	}
	strictVideo := p.requireClearVideo && handler == "vide"
	for _, spec := range []struct {
		box   mp4Box
		width uint64
	}{{fields["stts"], 8}, {fields["stsc"], 12}, {offsets, offsetWidth}} {
		count, err := p.entryCount(spec.box)
		if err != nil {
			return mp4Ordinary, err
		}
		if uint64(spec.box.size()-8) != uint64(count)*spec.width {
			return mp4Ordinary, unsupportedMP4("sample table count mismatch")
		}
		if strictVideo && count == 0 {
			return mp4Ordinary, unsupportedMP4("empty video sample or chunk table")
		}
	}
	if sizes.kind == "" {
		sizes = fields["stz2"]
	}
	if err := p.sampleSizes(sizes, strictVideo); err != nil {
		return mp4Ordinary, err
	}
	for _, name := range []string{"sgpd", "sbgp"} {
		if box := fields[name]; box.kind != "" {
			var group [8]byte
			if err := p.prefix(box, group[:]); err != nil {
				return mp4Ordinary, err
			}
			if string(group[4:]) == "seig" {
				return mp4Ordinary, unsupportedMP4("encrypted sample group")
			}
		}
	}
	return p.sampleDescriptions(fields["stsd"], handler, references)
}

func (p *mp4Parser) sampleSizes(box mp4Box, requireSamples bool) error {
	var header [12]byte
	if err := p.prefix(box, header[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(header[:4]) != 0 {
		return unsupportedMP4("invalid sample size header")
	}
	var bytes uint64
	count := uint64(binary.BigEndian.Uint32(header[8:]))
	if requireSamples && count == 0 {
		return unsupportedMP4("missing video samples")
	}
	if box.kind == "stz2" {
		bits := uint64(header[7])
		if bits != 4 && bits != 8 && bits != 16 {
			return unsupportedMP4("invalid compact sample size width")
		}
		bytes = (bits*count + 7) / 8
	} else if binary.BigEndian.Uint32(header[4:]) == 0 {
		bytes = count * 4
	}
	if uint64(box.size()-12) != bytes {
		return unsupportedMP4("sample size count mismatch")
	}
	return nil
}

func (p *mp4Parser) sampleDescriptions(box mp4Box, handler string, references uint32) (mp4TrackKind, error) {
	count, err := p.entryCount(box)
	if err != nil {
		return mp4Ordinary, err
	}
	if count == 0 || count > maxMP4Boxes {
		return mp4Ordinary, unsupportedMP4("invalid sample description count")
	}
	var seen uint32
	kind := mp4Ordinary
	err = p.walk(box, 8, func(entry mp4Box) error {
		var sample [8]byte
		if err := p.prefix(entry, sample[:]); err != nil {
			return err
		}
		ref := uint32(binary.BigEndian.Uint16(sample[6:]))
		if binary.BigEndian.Uint32(sample[:4]) != 0 || binary.BigEndian.Uint16(sample[4:6]) != 0 ||
			ref == 0 || ref > references {
			return unsupportedMP4("invalid sample data reference")
		}
		if p.requireClearVideo && handler == "vide" && !clearVideoSampleEntry(entry) {
			return unsupportedMP4("unrecognized clear video sample description")
		}
		seen++
		switch {
		case entry.kind == "tx3g":
			if handler != "sbtl" || count != 1 {
				return unsupportedMP4("ambiguous timed-text sample description")
			}
			kind = mp4TimedText
			return p.timedText(entry)
		case handler == "text" && entry.kind == "text" && count == 1:
			// QuickTime chapters use this pair. Confirm the incoming
			// chapter reference after every track has been read.
			kind = mp4LegacyText
		case subtitleMP4Handler(handler), subtitleMP4Entry(entry.kind):
			return unsupportedMP4("unsupported selectable text or caption track")
		}
		return nil
	})
	if err == nil && seen != count {
		err = unsupportedMP4("sample description count mismatch")
	}
	return kind, err
}

func clearVideoSampleEntry(entry mp4Box) bool {
	if entry.size() < 78 { // The fixed VisualSampleEntry fields.
		return false
	}
	switch entry.kind {
	case "avc1", "avc3", "hvc1", "hev1", "av01", "vp08", "vp09", "mp4v":
		return true
	}
	return false
}

func subtitleMP4Handler(kind string) bool {
	switch kind {
	case "sbtl", "subt", "subp", "text", "clcp":
		return true
	}
	return false
}

func subtitleMP4Entry(kind string) bool {
	switch kind {
	case "text", "wvtt", "stpp", "ttml", "sbtt", "c608", "c708":
		return true
	}
	return false
}

func (p *mp4Parser) timedText(entry mp4Box) error {
	const defaults = 38 // SampleEntry plus the display, box and style defaults.
	if entry.size() < defaults {
		return unsupportedMP4("short tx3g sample description")
	}
	fontTable := false
	err := p.walk(entry, defaults, func(box mp4Box) error {
		switch box.kind {
		case "ftab":
			if fontTable {
				return unsupportedMP4("duplicate timed-text font table")
			}
			fontTable = true
			return p.timedTextFonts(box)
		case "btrt", "free":
			return nil
		default:
			return unsupportedMP4("unrecognized timed-text sample extension")
		}
	})
	if err == nil && !fontTable {
		err = unsupportedMP4("missing timed-text font table")
	}
	return err
}

func (p *mp4Parser) timedTextFonts(box mp4Box) error {
	var count [2]byte
	if err := p.prefix(box, count[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint16(count[:])
	if n == 0 || n > maxMP4Boxes {
		return unsupportedMP4("invalid timed-text font count")
	}
	off := box.payload + 2
	for range n {
		var font [3]byte // font ID followed by a Pascal-string byte length.
		if box.end-off < 3 {
			return unsupportedMP4("truncated timed-text font")
		}
		if err := p.read(font[:], off); err != nil {
			return err
		}
		length := int64(font[2])
		if length == 0 || length > box.end-off-3 {
			return unsupportedMP4("invalid timed-text font name length")
		}
		off += 3 + length
	}
	if off != box.end {
		return unsupportedMP4("extra data in timed-text font table")
	}
	return nil
}
