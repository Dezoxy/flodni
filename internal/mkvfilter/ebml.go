package mkvfilter

import (
	"fmt"
	"io"
	"math/bits"
)

const maxElementHeader = 12 // A four-byte ID and an eight-byte size VINT.

type element struct {
	id      uint32
	start   int64
	payload int64
	end     int64
	unknown bool
}

func readAt(r io.ReaderAt, dst []byte, off int64) error {
	n, err := r.ReadAt(dst, off)
	if n == len(dst) && (err == nil || err == io.EOF) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read metadata at offset %d: %w", off, err)
}

func elementAt(r io.ReaderAt, off, end int64) (element, error) {
	header := [maxElementHeader]byte{}
	n := min(int64(len(header)), end-off)
	if n < 2 {
		return element{}, formatError("truncated element at offset %d", off)
	}
	if err := readAt(r, header[:n], off); err != nil {
		return element{}, err
	}
	return parseElement(header[:n], off, end)
}

func parseElement(header []byte, off, end int64) (element, error) {
	id, idWidth, err := vint(header)
	if err != nil {
		return element{}, err
	}
	if idWidth > 4 || id == vintMask(idWidth) || (idWidth > 1 && id < vintMask(idWidth-1)) {
		return element{}, formatError("invalid element ID at offset %d", off)
	}
	size, sizeWidth, err := vint(header[idWidth:])
	if err != nil {
		return element{}, err
	}
	payload := off + int64(idWidth+sizeWidth)
	e := element{
		id:      uint32(id | 1<<(7*idWidth)),
		start:   off,
		payload: payload,
		end:     end,
		unknown: size == vintMask(sizeWidth),
	}
	if !e.unknown {
		if size > uint64(end-payload) {
			return element{}, formatError("element %#x at offset %d exceeds its parent", e.id, off)
		}
		e.end = payload + int64(size)
	}
	return e, nil
}

func vint(b []byte) (uint64, int, error) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, formatError("missing or zero-width EBML VINT")
	}
	width := bits.LeadingZeros8(b[0]) + 1
	if width > len(b) {
		return 0, 0, formatError("truncated EBML VINT")
	}
	return unsigned(b[:width]) & vintMask(width), width, nil
}

func vintMask(width int) uint64 {
	return 1<<(7*width) - 1
}

func unsigned(b []byte) uint64 {
	var n uint64
	for _, v := range b {
		n = n<<8 | uint64(v)
	}
	return n
}

// metadata buffers small adjacent reads inside a master. Large opaque fields
// such as CodecPrivate can be skipped using their declared element lengths.
type metadata struct {
	planner   *planner
	end       int64
	offset    int64
	length    int64
	buffer    [4096]byte
	indexScan bool
}

func (m *metadata) read(off int64, n int) ([]byte, error) {
	length := int64(n)
	within := off - m.offset
	if within >= 0 && within <= m.length-length {
		return m.buffer[within : within+length], nil
	}
	chunk := min(int64(len(m.buffer)), m.end-off)
	if !m.indexScan {
		chunk = min(chunk, m.planner.bytesLeft)
	}
	if chunk < length {
		return nil, formatError("metadata read exceeds its bounds")
	}
	if err := readAt(m.planner.reader, m.buffer[:chunk], off); err != nil {
		return nil, err
	}
	m.offset = off
	m.length = chunk
	if !m.indexScan {
		m.planner.bytesLeft -= chunk
	}
	return m.buffer[:n], nil
}

func (m *metadata) elementAt(off, end int64) (element, error) {
	n := min(maxElementHeader, end-off)
	if n < 2 {
		return element{}, formatError("truncated element at offset %d", off)
	}
	head, err := m.read(off, int(n))
	if err != nil {
		return element{}, err
	}
	return parseElement(head, off, end)
}

func (m *metadata) uint(e element) (uint64, error) {
	n := e.end - e.payload
	if n < 1 || n > 8 {
		return 0, formatError("invalid unsigned integer size for element %#x", e.id)
	}
	b, err := m.read(e.payload, int(n))
	if err != nil {
		return 0, err
	}
	return unsigned(b), nil
}
