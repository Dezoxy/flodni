package usenet

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
)

func sealRAR4Header(h []byte) {
	binary.LittleEndian.PutUint16(h[5:], uint16(len(h)))
	binary.LittleEndian.PutUint16(h, uint16(crc32.ChecksumIEEE(h[2:])))
}

// The two articles bracket a stored payload. Include high size words, an
// extended modification time and all three optional end marker fields.
func rar4Articles(index int) (Article, Article) {
	le := binary.LittleEndian
	main := make([]byte, 13)
	main[2] = 0x73
	main[3] = 0x11
	if index == 0 {
		main[4] = 1
	}
	sealRAR4Header(main)
	file := make([]byte, 40)
	file[2] = 0x74
	le.PutUint16(file[3:], 0x91c0)
	if index > 0 {
		file[3] |= 1
	}
	if index < 2 {
		file[3] |= 2
	}
	le.PutUint32(file[7:], 1<<31)
	le.PutUint32(file[11:], 1<<31)
	le.PutUint32(file[36:], 1)
	file[15] = 3
	file[24] = 29
	file[25] = 0x30
	le.PutUint32(file[28:], 0100644)
	name := "clip.mkv"
	le.PutUint16(file[26:], uint16(len(name)))
	file = append(file, name...)
	file = append(file, 0, 0x90, 1)
	sealRAR4Header(file)
	end := make([]byte, 20)
	end[2] = 0x7b
	le.PutUint16(end[3:], 0x400e)
	if index < 2 {
		end[3] |= 1
	}
	le.PutUint16(end[11:], uint16(index))
	sealRAR4Header(end)
	head := append([]byte("Rar!\x1a\x07\x00"), main...)
	head = append(head, file...)
	size := int64(len(head)+len(end)) + 1<<31
	return Article{Size: size, Data: head}, Article{Size: size, Begin: size - int64(len(end)), Data: end}
}

func TestRAR4Volume(t *testing.T) {
	for i := range 3 {
		first, last := rar4Articles(i)
		got, err := parseRARVolume(first, last, i, 3)
		want := rarMember{name: "clip.mkv", offset: 71, length: 1 << 31, size: 3 << 31, version: 4}
		if err != nil || got != want {
			t.Fatalf("volume %d: %+v, %v", i, got, err)
		}
	}
}

func TestRAR4Unsupported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(main, file, end []byte)
	}{
		{"no volume", func(m, f, e []byte) { m[3] &^= 1 }},
		{"not first", func(m, f, e []byte) { m[4] = 0 }},
		{"solid", func(m, f, e []byte) { m[3] |= 8 }},
		{"encrypted headers", func(m, f, e []byte) { m[3] |= 128 }},
		{"wrong block", func(m, f, e []byte) { f[2] = 0x7a }},
		{"compressed", func(m, f, e []byte) { f[25] = 0x31 }},
		{"encrypted", func(m, f, e []byte) { f[3] |= 4 }},
		{"solid file", func(m, f, e []byte) { f[3] |= 16 }},
		{"not split", func(m, f, e []byte) { f[3] &^= 2 }},
		{"directory", func(m, f, e []byte) { f[3] |= 0xe0 }},
		{"unix link", func(m, f, e []byte) { f[29] = 0xa1 }},
		{"windows link", func(m, f, e []byte) { f[15] = 2; f[29] = 4 }},
		{"name", func(m, f, e []byte) { f[40] = '/' }},
		{"name length", func(m, f, e []byte) { f[27] = 0xff }},
		{"size overflow", func(m, f, e []byte) { f[39] = 0xff }},
		{"length overflow", func(m, f, e []byte) { f[35] = 0xff }},
		{"length mismatch", func(m, f, e []byte) { f[7]++ }},
		{"bad time", func(m, f, e []byte) { f[49] = 0xb0 }},
		{"wrong number", func(m, f, e []byte) { e[11] = 1 }},
		{"not continued", func(m, f, e []byte) { e[3] &^= 1 }},
		{"end padding", func(m, f, e []byte) { e[len(e)-1] = 1 }},
		{"extra end field", func(m, f, e []byte) { e[3] |= 0x10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, last := rar4Articles(0)
			main, file := first.Data[7:20], first.Data[20:]
			tc.mutate(main, file, last.Data)
			sealRAR4Header(main)
			sealRAR4Header(file)
			sealRAR4Header(last.Data)
			if _, err := parseRARVolume(first, last, 0, 3); !errors.Is(err, ErrUnsupported) {
				t.Fatal(err)
			}
		})
	}
}

func TestRAR4Boundaries(t *testing.T) {
	first, last := rar4Articles(0)
	reject := func(a, b Article, index, count int) {
		t.Helper()
		if _, err := parseRARVolume(a, b, index, count); !errors.Is(err, ErrUnsupported) {
			t.Fatal(err)
		}
	}
	reject(first, last, -1, 3)
	reject(first, last, 0, 1)
	reject(first, last, 0, 129)
	reject(first, last, 1, 3)
	for _, off := range []int{0, 7, 20} {
		first.Data[off] ^= 1
		reject(first, last, 0, 3)
		first.Data[off] ^= 1
	}
	last.Data[0] ^= 1
	reject(first, last, 0, 3)
	last.Data[0] ^= 1
	for i := range first.Data {
		a := first
		a.Data = a.Data[:i]
		reject(a, last, 0, 3)
	}
	for i := range last.Data {
		b := last
		b.Data = b.Data[i+1:]
		b.Begin += int64(i + 1)
		reject(first, b, 0, 3)
	}
	last.Data = append(last.Data, 0)
	last.Size++
	first.Size++
	reject(first, last, 0, 3)
}

func TestRAR4VolumeWithExtendedModificationTime(t *testing.T) {
	// Common WinRAR stored layout, one 32-bit file with two-byte EXTTIME
	// and a 20-byte end marker (data CRC, volume number and REV space).
	first, last := rar4Articles(0)
	file := first.Data[20:]
	binary.LittleEndian.PutUint16(file[3:], 0x9022)
	binary.LittleEndian.PutUint32(file[7:], 1024)
	binary.LittleEndian.PutUint32(file[11:], 2700)
	file[24] = 20
	file = append(file[:32], file[40:48]...)
	file = append(file, 0, 0xc0)
	sealRAR4Header(file)
	first.Data = first.Data[:20+len(file)]
	last.Begin = int64(len(first.Data)) + 1024
	first.Size = last.Begin + int64(len(last.Data))
	last.Size = first.Size
	m, err := parseRARVolume(first, last, 0, 3)
	if err != nil || m.offset != 62 || m.length != 1024 || m.size != 2700 {
		t.Fatalf("volume: %+v, %v", m, err)
	}
}
