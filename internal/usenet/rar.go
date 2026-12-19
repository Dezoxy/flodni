package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
)

// A stored, split file occupies one contiguous range per decoded volume.
// Size describes the whole file, length just the local payload.
type rarMember struct {
	name                 string
	offset, length, size int64
	version              int
	crypt                *archiveKey
}

func parseRARVolume(first, last Article, index, count int) (rarMember, error) {
	return (*rarDecoder)(nil).parse(context.Background(), first, last, index, count)
}

func (d *rarDecoder) parse(ctx context.Context, first, last Article, index, count int) (rarMember, error) {
	if err := ctx.Err(); err != nil {
		return rarMember{}, err
	}
	if count < 2 || count > maxVolumes || index < 0 || index >= count ||
		first.Begin != 0 || first.Size < int64(len(first.Data)) || first.Size != last.Size ||
		last.Begin < 0 || last.Begin != last.Size-int64(len(last.Data)) {
		return rarMember{}, reject(reasonArchiveHeader, ErrUnsupported)
	}
	if bytes.HasPrefix(first.Data, []byte("Rar!\x1a\x07\x01\x00")) {
		return d.parseRAR5(ctx, first, last, index, count)
	}
	return d.parseRAR4(ctx, first, last, index, count)
}

func rejectHeader(detail rejectionDetail) error {
	return rejection{reason: reasonArchiveHeader, detail: detail, cause: ErrUnsupported}
}

// An incomplete prefix does not establish a different file format.
func rejectSignature(data []byte) error {
	if bytes.HasPrefix([]byte("Rar!\x1a\x07\x01\x00"), data) {
		return rejectHeader(detailTruncated)
	}
	return rejectHeader(detailSignature)
}

func (d *rarDecoder) parseRAR4(ctx context.Context, first, last Article, index, count int) (rarMember, error) {
	const magic = "Rar!\x1a\x07\x00"
	if !bytes.HasPrefix(first.Data, []byte(magic)) {
		return rarMember{}, rejectSignature(first.Data)
	}
	main, flags, detail := rar4Header(first.Data[len(magic):], 0x73)
	const encryptedHeaders = 0x0080
	// The main header is always clear, even with encryption enabled.
	if len(main) != 13 {
		return rarMember{}, rejectHeader(detail)
	}
	if flags&^(0x0115|encryptedHeaders) != 0 || flags&1 == 0 {
		return rarMember{}, rejectHeader(detailUnsupportedFlags)
	}
	if (flags&0x100 != 0) != (index == 0) {
		return rarMember{}, rejectHeader(detailVolumeMismatch)
	}
	if !bytes.Equal(main[7:], make([]byte, 6)) {
		return rarMember{}, rejectHeader("")
	}
	headerCrypt := flags&encryptedHeaders != 0
	start := len(magic) + len(main)
	fileData, headerSize, err := d.openRAR4Header(ctx, first.Data[start:], headerCrypt)
	if err != nil {
		return rarMember{}, err
	}
	file, flags, _ := rar4Header(fileData, 0x74)
	const memberCrypt, memberSalt = 0x0004, 0x0400
	encrypted := flags&memberCrypt != 0
	if len(file) < 32 || flags&0x8000 == 0 || flags&^(0x93e3|memberCrypt|memberSalt) != 0 || flags&0xe0 == 0xe0 ||
		(flags&1 != 0) != (index > 0) || (flags&2 != 0) != (index < count-1) ||
		encrypted != (flags&memberSalt != 0) || headerCrypt && !encrypted || encrypted && file[24] < 29 ||
		file[24] < 15 || file[24] > 36 || !rar4Regular(file) {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	if file[25] != 0x30 {
		return rarMember{}, reject(reasonArchiveCompression, ErrUnsupported)
	}

	le := binary.LittleEndian
	length := int64(le.Uint32(file[7:]))
	size := int64(le.Uint32(file[11:]))
	nameAt := 32
	if flags&0x0100 != 0 {
		if len(file) < 40 {
			return rarMember{}, reject(reasonArchiveSpan, ErrUnsupported)
		}
		length |= int64(le.Uint32(file[32:])) << 32
		size |= int64(le.Uint32(file[36:])) << 32
		nameAt = 40
	} else if size == 0xffffffff { // unknown unpacked size
		return rarMember{}, reject(reasonArchiveSpan, ErrUnsupported)
	}
	endName := nameAt + int(le.Uint16(file[26:]))
	endSalt := endName
	if encrypted {
		endSalt += 8
	}
	if endSalt > len(file) || !rar4Times(file[endSalt:], flags&0x1000 != 0) {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	// Alternate encoded Unicode suffixes are still outside this subset.
	name := string(file[nameAt:endName])
	if _, err := archiveVideoName(name); err != nil {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	if !headerCrypt {
		headerSize = len(file)
	}
	offset := int64(start + headerSize)
	if length <= 0 || size <= 0 || !encrypted && size <= length || length > first.Size-offset || offset+length < last.Begin {
		return rarMember{}, reject(reasonArchiveSpan, ErrUnsupported)
	}
	lastData := last.Data[offset+length-last.Begin:]
	end, endSize, err := d.openRAR4Header(ctx, lastData, headerCrypt)
	if err != nil {
		return rarMember{}, err
	}
	if endSize != len(lastData) || !rar4End(end, index, count) {
		return rarMember{}, reject(reasonArchiveTail, ErrUnsupported)
	}
	var key *archiveKey
	if encrypted {
		key, err = d.rar4Key(ctx, [8]byte(file[endName:endSalt]))
		if err != nil {
			return rarMember{}, err
		}
	}
	return rarMember{name: name, offset: offset, length: length, size: size, version: 4, crypt: key}, nil
}

func (d *rarDecoder) openRAR4Header(ctx context.Context, data []byte, encrypted bool) ([]byte, int, error) {
	if !encrypted {
		return data, len(data), nil
	}
	const saltSize = 8
	if len(data) < saltSize+16 {
		return nil, 0, reject(reasonArchiveEncryption, ErrUnsupported)
	}
	key, err := d.rar4Key(ctx, [8]byte(data[:saltSize]))
	if err != nil {
		return nil, 0, err
	}
	header, n := openRARHeader(data[saltSize:], key, func(plain []byte) int {
		return int(binary.LittleEndian.Uint16(plain[5:]))
	})
	if n == 0 {
		return nil, 0, reject(reasonArchiveEncryption, ErrUnsupported)
	}
	return header, saltSize + n, nil
}

// RAR 4.x headers carry the low 16 bits of CRC32 over type through header end.
func rar4Header(data []byte, kind byte) ([]byte, uint16, rejectionDetail) {
	le := binary.LittleEndian
	if len(data) < 7 {
		return nil, 0, detailTruncated
	}
	n := int(le.Uint16(data[5:]))
	if data[2] != kind || n < 7 {
		return nil, 0, ""
	}
	if n > len(data) {
		return nil, 0, detailTruncated
	}
	if le.Uint16(data) != uint16(crc32.ChecksumIEEE(data[2:n])) {
		return nil, 0, detailChecksum
	}
	return data[:n], le.Uint16(data[3:]), ""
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
	end, flags, _ := rar4Header(data, 0x7b)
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
