package usenet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
)

func rar5TestBlock(fields ...byte) []byte {
	header := binary.AppendUvarint(nil, uint64(len(fields)))
	header = append(header, fields...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(header)), header...)
}

func rar5TestVolume(main, file, payload, end []byte) Article {
	data := bytes.Join([][]byte{[]byte("Rar!\x1a\x07\x01\x00"), rar5TestBlock(main...), rar5TestBlock(file...), payload, rar5TestBlock(end...)}, nil)
	return Article{Data: data, Size: int64(len(data)), Part: 1}
}

func TestRAR5StoredRelease(t *testing.T) {
	// Both volumes carry the full member size. The first volume also
	// includes a preallocated locator and a Unix file time record.
	first := rar5TestVolume([]byte{1, 1, 4, 1, 3, 1, 1, 0},
		append([]byte{2, 0x13, 7, 6, 0, 10, 0, 0, 0, 5, 'a', '.', 'm', 'k', 'v'}, 6, 3, 3, 1, 2, 3, 4),
		[]byte("\x1a\x45\xdf\xa3ab"), []byte{5, 4, 1})
	last := rar5TestVolume([]byte{1, 0, 3, 1},
		append([]byte{2, 0x0a, 4, 0, 10, 0, 0, 0, 5}, "a.mkv"...),
		[]byte("cdef"), []byte{5, 4, 0})
	for i, a := range []Article{first, last} {
		head, tail := a, a
		head.Data = a.Data[:len(a.Data)-8]
		tail.Begin, tail.Data = a.Size-8, a.Data[len(a.Data)-8:]
		m, err := parseRAR5(head, tail, i, 2)
		if err != nil || m.version != 5 || m.name != "a.mkv" || m.size != 10 || m.length != int64(6-i*2) || m.offset+m.length != tail.Begin {
			t.Fatalf("volume %d: %+v %v", i, m, err)
		}
	}
	s := &stubSource{articles: map[string]Article{"a@example.invalid": first, "b@example.invalid": last}}
	lib, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := lib.Add(t.Context(), []byte(`<nzb>
	<file subject="clip.part01.rar"><segments><segment bytes="123" number="1">a@example.invalid</segment></segments></file>
	<file subject="clip.part02.rar"><segments><segment bytes="123" number="1">b@example.invalid</segment></segments></file>
	</nzb>`))
	if err != nil || len(r.Files) != 1 || r.Files[0].Name != "a.mkv" || r.Files[0].Size != 10 {
		t.Fatalf("import %+v %v", r, err)
	}
	buf := make([]byte, 6)
	n, err := lib.ReadAt(t.Context(), r.Files[0], buf, 4)
	if err != nil || n != 6 || string(buf) != "abcdef" {
		t.Fatalf("cross-volume read %d %q %v", n, buf, err)
	}
}

func TestRAR5RejectInvalid(t *testing.T) {
	main := []byte{1, 0, 1}
	file := append([]byte{2, 0x12, 4, 0, 8, 0, 0, 0, 5}, "a.mkv"...)
	data := []byte("abcd")
	end := []byte{5, 4, 1}
	makeVolume := func(header []byte) Article { return rar5TestVolume(main, header, data, end) }
	reject := func(a Article) {
		t.Helper()
		if _, err := parseRAR5(a, a, 0, 2); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("accepted %x: %v", a.Data, err)
		}
	}
	valid := makeVolume(file)
	if _, err := parseRAR5(valid, valid, 0, 2); err != nil {
		t.Fatal(err)
	}
	for i := range valid.Data {
		short := valid
		short.Size, short.Data = int64(i), valid.Data[:i]
		reject(short)
	}
	for _, i := range []int{0, 8, 16, len(valid.Data) - 1} {
		a := makeVolume(file)
		a.Data[i] ^= 1
		reject(a)
	}
	for _, hdr := range [][]byte{{4, 0, 1}, {1, 0, 5}, {1, 0, 3, 1}, {1, 0, 0}} {
		reject(rar5TestVolume(hdr, file, data, end))
	}
	reject(rar5TestVolume(main, file, data, []byte{5, 4, 0}))
	for _, change := range []struct{ field, value byte }{
		{0, 3}, {1, 2}, {1, 0x1a}, {2, 3}, {2, 5}, {3, 1}, {3, 8}, {5, 0x10},
		{6, 0x40}, {7, 2}, {8, 6},
	} {
		header := bytes.Clone(file)
		header[change.field] = change.value
		reject(makeVolume(header))
	}
	for _, extra := range [][]byte{{1, 1}, {1, 5}, {1, 3}, {20, 3}, {0}} {
		header := append([]byte{2, 0x13, byte(len(extra))}, file[2:]...)
		reject(makeVolume(append(header, extra...)))
	}
	reject(makeVolume(append([]byte{2, 0x12, 4, 0, 8, 0, 0x80, 1}, file[7:]...)))
	reject(makeVolume(append([]byte{2, 0x12}, bytes.Repeat([]byte{0xff}, 10)...)))
	reject(makeVolume(append([]byte{2, 0x12}, binary.AppendUvarint(nil, 1<<63)...)))
}

func TestRAR5MiddleVolume(t *testing.T) {
	// Stored split with a padded zero compression vint, Unix regular mode,
	// optional modification time, data CRC and a BLAKE2sp hash record.
	payload := []byte("abcd")
	file := binary.AppendUvarint([]byte{2, 0x1b, 35, 4, 6, 12}, 0100644)
	file = binary.LittleEndian.AppendUint32(file, 100)
	file = binary.LittleEndian.AppendUint32(file, crc32.ChecksumIEEE(payload))
	file = append(file, 0x80, 0, 1, 5)
	file = append(file, "a.mkv"...)
	file = append(file, 34, 2, 0)
	file = append(file, make([]byte, 32)...)
	a := rar5TestVolume([]byte{1, 5, 4, 3, 1, 3, 1, 1, 0}, file, payload, []byte{5, 4, 1})
	a.Data = append(a.Data, make([]byte, 15)...)
	a.Size = int64(len(a.Data))
	m, err := parseRARVolume(a, a, 1, 3)
	if err != nil || m.length != 4 || m.size != 12 || !bytes.Equal(a.Data[m.offset:m.offset+m.length], payload) {
		t.Fatalf("middle volume %+v: %v", m, err)
	}
	for _, i := range []int{0, 2, 3} {
		if _, err := parseRARVolume(a, a, i, 4); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("wrong volume number %d: %v", i, err)
		}
	}
	a.Data[len(a.Data)-1] = 1
	if _, err := parseRARVolume(a, a, 1, 3); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("nonzero trailing bytes: %v", err)
	}
}
