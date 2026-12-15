package usenet

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"unicode/utf8"
)

// A stored, split file occupies one contiguous range per decoded volume.
// Size describes the whole file, length just the local payload.
type rarMember struct {
	name                 string
	offset, length, size int64
	version              int
}

func parseRARVolume(first, last Article, index, count int) (rarMember, error) {
	if count < 2 || count > maxVolumes || index < 0 || index >= count ||
		first.Begin != 0 || first.Size < int64(len(first.Data)) || first.Size != last.Size ||
		last.Begin < 0 || last.Begin != last.Size-int64(len(last.Data)) {
		return rarMember{}, ErrUnsupported
	}
	if bytes.HasPrefix(first.Data, []byte("Rar!\x1a\x07\x01\x00")) {
		return parseRAR5(first, last, index, count)
	}
	const magic = "Rar!\x1a\x07\x00"
	if !bytes.HasPrefix(first.Data, []byte(magic)) {
		return rarMember{}, ErrUnsupported
	}
	main, flags := rar4Header(first.Data[len(magic):], 0x73)
	// Only volume, lock, new numbering and first volume flags. No comment,
	// encryption, solid stream, recovery record or extra main header data.
	if len(main) != 13 || flags&^0x0115 != 0 || flags&1 == 0 || (flags&0x100 != 0) != (index == 0) ||
		!bytes.Equal(main[7:], make([]byte, 6)) {
		return rarMember{}, ErrUnsupported
	}
	file, flags := rar4Header(first.Data[len(magic)+len(main):], 0x74)
	if len(file) < 32 || flags&0x8000 == 0 || flags&^0x93e3 != 0 || flags&0xe0 == 0xe0 ||
		(flags&1 != 0) != (index > 0) || (flags&2 != 0) != (index < count-1) ||
		file[24] < 15 || file[24] > 36 || file[25] != 0x30 || !rar4Regular(file) {
		return rarMember{}, ErrUnsupported
	}

	le := binary.LittleEndian
	length := int64(le.Uint32(file[7:]))
	size := int64(le.Uint32(file[11:]))
	nameAt := 32
	if flags&0x0100 != 0 {
		if len(file) < 40 {
			return rarMember{}, ErrUnsupported
		}
		length |= int64(le.Uint32(file[32:])) << 32
		size |= int64(le.Uint32(file[36:])) << 32
		nameAt = 40
	} else if size == 0xffffffff { // unknown unpacked size
		return rarMember{}, ErrUnsupported
	}
	endName := nameAt + int(le.Uint16(file[26:]))
	if endName > len(file) || !rar4Times(file[endName:], flags&0x1000 != 0) {
		return rarMember{}, ErrUnsupported
	}
	// No alternate encoded Unicode suffixes or nested paths.
	name := string(file[nameAt:endName])
	if checked, err := checkVideoName(name); !utf8.ValidString(name) || err != nil || checked == "" {
		return rarMember{}, ErrUnsupported
	}
	offset := int64(len(magic) + len(main) + len(file))
	if length <= 0 || size <= length || length > first.Size-offset || offset+length < last.Begin {
		return rarMember{}, ErrUnsupported
	}
	if !rar4End(last.Data[offset+length-last.Begin:], index, count) {
		return rarMember{}, ErrUnsupported
	}
	return rarMember{name: name, offset: offset, length: length, size: size, version: 4}, nil
}

// RAR 4.x headers carry the low 16 bits of CRC32 over type through header end.
func rar4Header(data []byte, kind byte) ([]byte, uint16) {
	le := binary.LittleEndian
	if len(data) < 7 || data[2] != kind {
		return nil, 0
	}
	n := int(le.Uint16(data[5:]))
	if n < 7 || n > len(data) || le.Uint16(data) != uint16(crc32.ChecksumIEEE(data[2:n])) {
		return nil, 0
	}
	return data[:n], le.Uint16(data[3:])
}

func rar4Regular(file []byte) bool {
	attr := binary.LittleEndian.Uint32(file[28:])
	switch file[15] {
	case 0, 1, 2: // DOS, OS/2 and Windows: no volume, directory, device or reparse point.
		return attr&0x458 == 0
	case 3: // Unix regular file.
		return attr&0170000 == 0100000
	}
	return false
}

// Extended time uses one nibble per timestamp. The modification date
// already lives in the fixed file header. Only fractional bytes follow it.
func rar4Times(data []byte, extended bool) bool {
	if !extended {
		return len(data) == 0
	}
	if len(data) < 2 {
		return false
	}
	modes := binary.LittleEndian.Uint16(data)
	n := 2
	for i := range 4 {
		mode := (modes >> (12 - 4*i)) & 15
		if mode&8 != 0 {
			if i != 0 {
				n += 4
			}
			n += int(mode & 3)
		} else if mode != 0 {
			return false
		}
	}
	return n == len(data)
}

func rar4End(data []byte, index, count int) bool {
	end, flags := rar4Header(data, 0x7b)
	if end == nil || len(end) != len(data) || flags&^0x400f != 0 || (flags&1 != 0) != (index < count-1) {
		return false
	}
	pos := 7
	if flags&2 != 0 {
		// Whole volume CRC cannot be verified from two articles.
		pos += 4
	}
	if flags&8 != 0 {
		if len(end) < pos+2 || int(binary.LittleEndian.Uint16(end[pos:])) != index {
			return false
		}
		pos += 2
	}
	if flags&4 != 0 { // Seven reserved zero bytes for recovery volumes.
		return len(end) == pos+7 && bytes.Equal(end[pos:], make([]byte, 7))
	}
	return len(end) == pos
}
