package usenetcache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"os"
)

const (
	directoryName = "usenet-v1"
	schema        = "FLUSNET1"
	headerSize    = len(schema) + 8 + 4 + sha256.Size
)

type header [headerSize]byte

func validRange(offset, length int64) bool {
	return offset >= 0 && length > 0 && length <= maxData && offset <= math.MaxInt64-length
}

func checksum(key [32]byte, fields, data []byte) []byte {
	digest := sha256.New()
	_, _ = digest.Write(fields)
	_, _ = digest.Write(key[:])
	_, _ = digest.Write(data)
	return digest.Sum(nil)
}

func makeHeader(key [32]byte, value record) (out header) {
	copy(out[:], schema)
	binary.BigEndian.PutUint64(out[len(schema):], uint64(value.offset))
	binary.BigEndian.PutUint32(out[len(schema)+8:], uint32(len(value.data)))
	copy(out[headerSize-sha256.Size:], checksum(key, out[:headerSize-sha256.Size], value.data))
	return out
}

func (h header) recordRange(size uint64) (offset int64, length int, ok bool) {
	if string(h[:len(schema)]) != schema {
		return 0, 0, false
	}
	offset = int64(binary.BigEndian.Uint64(h[len(schema):]))
	length = int(binary.BigEndian.Uint32(h[len(schema)+8:]))
	return offset, length, validRange(offset, int64(length)) && uint64(headerSize+length) == size
}

func readRecord(file *os.File, key [32]byte, size uint64) (record, bool) {
	var h header
	if _, err := io.ReadFull(file, h[:]); err != nil {
		return record{}, false
	}
	offset, length, ok := h.recordRange(size)
	if !ok {
		return record{}, false
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(file, data); err != nil ||
		!bytes.Equal(h[headerSize-sha256.Size:], checksum(key, h[:headerSize-sha256.Size], data)) {
		return record{}, false
	}
	return record{offset, data}, true
}

func entryName(key [32]byte) string { return hex.EncodeToString(key[:]) }

func parseName(name string) (key [32]byte, ok bool) {
	if len(name) != 2*len(key) {
		return key, false
	}
	_, err := hex.Decode(key[:], []byte(name))
	return key, err == nil && entryName(key) == name
}

func covers(offset, size, otherOffset, otherSize int64) bool {
	return offset <= otherOffset && offset+size >= otherOffset+otherSize
}
