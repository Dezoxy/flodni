package usenet

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/binary"
	"hash/crc32"
	"math"
	"math/bits"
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

type rar5Encryption struct {
	salt  rar5Salt
	iv    [aes.BlockSize]byte
	check []byte
}

func (e *rar5Encryption) read(b rar5Bytes, member bool) bool {
	if b.vint() != 0 { // AES-256
		return false
	}
	flags := b.vint()
	// An archive check is mandatory. The file-checksum tweak may accompany
	// the member check and does not change the member's ciphertext.
	if flags != 1 && (!member || flags != 3) {
		return false
	}
	count := b.take(1)
	salt := b.take(16)
	if member {
		copy(e.iv[:], b.take(aes.BlockSize))
	}
	check := b.take(12)
	if !b.done() {
		return false
	}
	e.salt = rar5Salt{salt: [16]byte(salt), log2: count[0]}
	e.check = check
	return true
}

// Only consume metadata that cannot change the interpretation of the member.
// A preallocated locator is harmless when all service offsets are zero.
func (b rar5Bytes) validExtras(kind int64, crypt *rar5Encryption) bool {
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
		case kind == 2 && tag == 1:
			if crypt == nil || crypt.check != nil || !crypt.read(record, true) {
				return false
			}
			continue
		default: // includes redirection and alternate streams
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
func (b *rar5Bytes) block(kind, flags int64, key []byte, crypt *rar5Encryption) (rar5Bytes, int64, rejectionDetail) {
	if key != nil {
		iv := b.take(aes.BlockSize)
		if iv == nil {
			return nil, 0, detailTruncated
		}
		data, n := openRARHeader(*b, &archiveKey{key: key, iv: [aes.BlockSize]byte(iv)}, rar5HeaderSize)
		if n == 0 {
			return nil, 0, ""
		}
		b.take(int64(n))
		plain := rar5Bytes(data)
		return plain.block(kind, flags, nil, crypt)
	}
	checksum := b.take(4)
	if checksum == nil {
		return nil, 0, detailTruncated
	}
	start := *b
	size, n := binary.Uvarint(start)
	if n == 0 && len(start) < 3 {
		return nil, 0, detailTruncated
	}
	if n < 1 || n > 3 {
		return nil, 0, ""
	}
	if size > uint64(len(start)-n) {
		return nil, 0, detailTruncated
	}
	raw := b.take(int64(n) + int64(size))
	if crc32.ChecksumIEEE(raw) != binary.LittleEndian.Uint32(checksum) {
		return nil, 0, detailChecksum
	}
	fields := raw[n:]
	if fields.vint() != kind {
		return nil, 0, ""
	}
	// The skip-if-unknown bit does not affect a known header type.
	common := fields.vint()
	if common < 0 {
		return nil, 0, ""
	}
	if common&^5 != flags {
		return nil, 0, detailUnsupportedFlags
	}
	var extra, packed int64
	if common&1 != 0 {
		extra = fields.vint()
		if extra <= 0 {
			return nil, 0, ""
		}
	}
	if common&2 != 0 {
		packed = fields.vint()
		if packed <= 0 {
			return nil, 0, ""
		}
	}
	core := fields.take(int64(len(fields)) - extra)
	if !fields.validExtras(kind, crypt) {
		return nil, 0, ""
	}
	return core, packed, ""
}

func rar5HeaderSize(head []byte) int {
	size, width := binary.Uvarint(head[4:])
	if width < 1 || width > 3 {
		return 0
	}
	return 4 + width + int(size)
}

func (b rar5Bytes) startsEncryption() bool {
	b.take(4) // CRC
	b.vint()  // header size
	return b.vint() == 4
}

func parseRAR5(first, last Article, index, count int) (rarMember, error) {
	return (*rarDecoder)(nil).parseRAR5(context.Background(), first, last, index, count)
}

func (d *rarDecoder) parseRAR5(ctx context.Context, first, last Article, index, count int) (rarMember, error) {
	const magic = "Rar!\x1a\x07\x01\x00"
	if !bytes.HasPrefix(first.Data, []byte(magic)) {
		return rarMember{}, rejectSignature(first.Data)
	}
	b := rar5Bytes(first.Data[len(magic):])
	var headerKey []byte
	if b.startsEncryption() {
		block, _, _ := b.block(4, 0, nil, nil)
		var crypt rar5Encryption
		if !crypt.read(block, false) {
			return rarMember{}, reject(reasonArchiveEncryption, ErrUnsupported)
		}
		secret, err := d.rar5Key(ctx, crypt.salt, crypt.check)
		if err != nil {
			return rarMember{}, err
		}
		headerKey = secret.key[:]
	}
	main, _, detail := b.block(1, 0, headerKey, nil)
	if main == nil {
		return rarMember{}, rejectHeader(detail)
	}
	archiveFlags := main.vint()
	if archiveFlags < 0 {
		return rarMember{}, rejectHeader("")
	}
	if archiveFlags&^0x13 != 0 || archiveFlags&1 == 0 {
		return rarMember{}, rejectHeader(detailUnsupportedFlags)
	}
	if (archiveFlags&2 != 0) != (index > 0) {
		return rarMember{}, rejectHeader(detailVolumeMismatch)
	}
	split, more := int64(2), int64(0)
	if index > 0 {
		if len(main) == 0 {
			return rarMember{}, rejectHeader(detailTruncated)
		}
		number := main.vint()
		if number < 0 {
			return rarMember{}, rejectHeader("")
		}
		if number != int64(index) {
			return rarMember{}, rejectHeader(detailVolumeMismatch)
		}
		split |= 8 // from previous
	}
	if index+1 < count {
		split |= 16 // continues in next
		more = 1
	}
	if !main.done() {
		return rarMember{}, rejectHeader("")
	}
	var memberCrypt rar5Encryption
	file, packed, _ := b.block(2, split, headerKey, &memberCrypt)
	encrypted := memberCrypt.check != nil
	flags, size, attrs := file.vint(), file.vint(), file.vint()
	if flags&^6 != 0 || size <= 0 || !encrypted && size <= packed || headerKey != nil && !encrypted || attrs < 0 || attrs > math.MaxUint32 {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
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
		return rarMember{}, reject(reasonArchiveCompression, ErrUnsupported)
	}
	if host == 0 && attrs&0x458 != 0 || host == 1 && attrs&0xf000 != 0x8000 || host < 0 || host > 1 {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	name := file.take(file.vint())
	if !file.done() {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	if _, err := archiveVideoName(string(name)); err != nil {
		return rarMember{}, reject(reasonArchiveMember, ErrUnsupported)
	}
	offset := int64(len(first.Data) - len(b))
	if packed <= 0 || packed > first.Size-offset || last.Begin < 0 || last.Begin > offset+packed {
		return rarMember{}, reject(reasonArchiveSpan, ErrUnsupported)
	}
	tail := rar5Bytes(last.Data)
	tail.take(offset + packed - last.Begin)
	end, _, _ := tail.block(5, 0, headerKey, nil)
	if end.vint() != more || !end.done() || len(tail) > 4096 || len(bytes.Trim(tail, "\x00")) != 0 {
		return rarMember{}, reject(reasonArchiveTail, ErrUnsupported)
	}
	var key *archiveKey
	if encrypted {
		secret, err := d.rar5Key(ctx, memberCrypt.salt, memberCrypt.check)
		if err != nil {
			return rarMember{}, err
		}
		key = &archiveKey{key: secret.key[:], iv: memberCrypt.iv}
	}
	return rarMember{name: string(name), version: 5, size: size, offset: offset, length: packed, crypt: key}, nil
}
