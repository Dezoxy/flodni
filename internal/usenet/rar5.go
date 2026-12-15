package usenet

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math"
	"math/bits"
	"unicode/utf8"
)

// RAR 5.0 archive format (https://www.rarlab.com/technote.htm).
// A nil cursor marks an invalid read. A valid exhausted cursor is non-nil.
type rar5Bytes []byte

func (b *rar5Bytes) take(n int64) rar5Bytes {
	if n < 0 || n > int64(len(*b)) {
		*b = nil
		return nil
	}
	data := (*b)[:n]
	*b = (*b)[n:]
	return data
}

func (b *rar5Bytes) vint() int64 {
	v, n := binary.Uvarint(*b)
	if n <= 0 || v > math.MaxInt64 {
		*b = nil
		return -1
	}
	*b = (*b)[n:]
	return int64(v)
}

func (b rar5Bytes) done() bool { return b != nil && len(b) == 0 }

// Only consume metadata that cannot change the interpretation of the member.
// A preallocated locator is harmless when all service offsets are zero.
func (b rar5Bytes) validExtras(kind int64) bool {
	for len(b) > 0 {
		record := b.take(b.vint())
		tag := record.vint()
		switch {
		case kind == 1 && tag == 1:
			flags := record.vint()
			if flags&^3 != 0 {
				return false
			}
			for range bits.OnesCount64(uint64(flags)) {
				if record.vint() != 0 {
					return false
				}
			}
		case kind == 2 && tag == 2: // BLAKE2sp
			if record.vint() != 0 {
				return false
			}
			record.take(32)
		case kind == 2 && tag == 3: // mtime, ctime, atime
			flags := record.vint()
			const unix, nanos = 1, 0x10
			if flags&^0x1f != 0 || flags&(unix|nanos) == nanos {
				return false
			}
			width := 8
			if flags&(unix|nanos) == unix {
				width = 4
			}
			record.take(int64(width * bits.OnesCount64(uint64(flags&14))))
		default: // includes encryption, redirection and alternate streams
			return false
		}
		if !record.done() {
			return false
		}
	}
	return b.done()
}

// block validates one exact header and leaves the cursor at the first byte
// after it. CRC includes the encoded header length, even for padded vints.
func (b *rar5Bytes) block(kind, flags int64) (rar5Bytes, int64) {
	checksum := b.take(4)
	if checksum == nil {
		return nil, 0
	}
	start := *b
	size, n := binary.Uvarint(start)
	if n < 1 || n > 3 || size > uint64(len(start)-n) {
		return nil, 0
	}
	raw := b.take(int64(n) + int64(size))
	if crc32.ChecksumIEEE(raw) != binary.LittleEndian.Uint32(checksum) {
		return nil, 0
	}
	fields := raw[n:]
	if fields.vint() != kind {
		return nil, 0
	}
	// The skip-if-unknown bit does not affect a known header type.
	common := fields.vint()
	if common&^5 != flags {
		return nil, 0
	}
	var extra, packed int64
	if common&1 != 0 {
		extra = fields.vint()
		if extra <= 0 {
			return nil, 0
		}
	}
	if common&2 != 0 {
		packed = fields.vint()
		if packed <= 0 {
			return nil, 0
		}
	}
	core := fields.take(int64(len(fields)) - extra)
	if !fields.validExtras(kind) {
		return nil, 0
	}
	return core, packed
}

func parseRAR5(first, last Article, index, count int) (rarMember, error) {
	const magic = "Rar!\x1a\x07\x01\x00"
	if !bytes.HasPrefix(first.Data, []byte(magic)) {
		return rarMember{}, ErrUnsupported
	}
	b := rar5Bytes(first.Data[len(magic):])
	main, _ := b.block(1, 0)
	archiveFlags, split, more := int64(1), int64(2), int64(0)
	if index > 0 {
		archiveFlags |= 2 // volume number present
		split |= 8        // from previous
	}
	if index+1 < count {
		split |= 16 // continues in next
		more = 1
	}
	if main.vint()&^0x10 != archiveFlags || index > 0 && main.vint() != int64(index) || !main.done() {
		return rarMember{}, ErrUnsupported
	}
	file, packed := b.block(2, split)
	flags, size, attrs := file.vint(), file.vint(), file.vint()
	if flags&^6 != 0 || size <= packed || attrs < 0 || attrs > math.MaxUint32 {
		return rarMember{}, ErrUnsupported
	}
	if flags&2 != 0 {
		file.take(4) // Unix mtime
	}
	if flags&4 != 0 {
		file.take(4) // data CRC, unverifiable by endpoint probes alone
	}
	compression, host := file.vint(), file.vint()
	// Stored, non-solid. The dictionary size does not affect stored bytes.
	if compression&^0x3c00 != 0 && compression&^0x1ffc00 != 1 || (compression>>10)&31 > 23 {
		return rarMember{}, ErrUnsupported
	}
	if host == 0 && attrs&0x458 != 0 || host == 1 && attrs&0xf000 != 0x8000 || host < 0 || host > 1 {
		return rarMember{}, ErrUnsupported
	}
	name := file.take(file.vint())
	if !file.done() || len(name) == 0 || len(name) > 255 || !utf8.Valid(name) {
		return rarMember{}, ErrUnsupported
	}
	if checked, err := checkVideoName(string(name)); err != nil || checked == "" {
		return rarMember{}, ErrUnsupported
	}
	offset := int64(len(first.Data) - len(b))
	if packed > first.Size-offset || last.Begin < 0 || last.Begin > offset+packed {
		return rarMember{}, ErrUnsupported
	}
	tail := rar5Bytes(last.Data)
	tail.take(offset + packed - last.Begin)
	end, _ := tail.block(5, 0)
	if end.vint() != more || !end.done() || len(tail) > 4096 || len(bytes.Trim(tail, "\x00")) != 0 {
		return rarMember{}, ErrUnsupported
	}
	return rarMember{name: string(name), version: 5, size: size, offset: offset, length: packed}, nil
}
