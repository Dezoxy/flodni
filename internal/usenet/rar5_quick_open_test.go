package usenet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"slices"
	"testing"
)

func quickOpenVideo() []byte {
	video := make([]byte, 3072)
	for i := range video {
		video[i] = byte(i % 251)
	}
	copy(video, "\x1a\x45\xdf\xa3")
	return video
}

// Build the three stored parts directly from the RAR5 format. Use padded
// locator and compression vints and a single cache structure per volume.
func quickOpenVolume(video []byte, index int, fault string) []byte {
	payload := video[index*1024 : (index+1)*1024]
	checked := payload
	split, more := byte(2), byte(1)
	main := []byte{1, 1, 8, 1}
	if index > 0 {
		main = []byte{1, 1, 8, 3, byte(index)}
		split |= 8
	}
	if index < 2 {
		split |= 16
	} else {
		checked, more = video, 0 // the last part stores the full member CRC
	}
	file := binary.AppendUvarint([]byte{2, split}, uint64(len(payload)))
	file = binary.AppendUvarint(append(file, 4), uint64(len(video)))
	file = binary.LittleEndian.AppendUint32(append(file, 0x20), crc32.ChecksumIEEE(checked))
	file = append(file, 0x80, 0, 0, 11)
	file = append(file, "fixture.mkv"...)
	// A complete encryption extra must not be accepted on either block.
	withEncryption := func(fields []byte) []byte {
		record := append([]byte{1, 0, 1, 10}, make([]byte, 44)...)
		fields[1] |= 1
		return slices.Concat(fields[:2], []byte{byte(len(record) + 1)}, fields[2:], []byte{byte(len(record))}, record)
	}
	if fault == "encrypted member" {
		file = withEncryption(file)
	}
	header := rar5TestBlock(file...)

	// The locator is relative to the main header, the cache offset to QO.
	distance := len(header) + len(payload)
	locator := []byte{7, 1, 1, 0x80, 0x80, 0x80, 0x80, 0}
	if fault == "duplicate locator" {
		main[2] += 8
		main = append(main, locator...)
	}
	position := len(rar5TestBlock(append(main, locator...)...)) + distance
	switch fault {
	case "zero locator":
		position = 0
	case "wrong locator":
		position++
	case "recovery locator":
		locator[2] = 2
	case "wrong cache offset":
		distance--
	case "different cached name":
		file[len(file)-5] = 'x'
	}
	locator[3] |= byte(position & 127)
	locator[4] |= byte(position >> 7)
	main = rar5TestBlock(append(main, locator...)...)

	cache := binary.AppendUvarint([]byte{0}, uint64(distance))
	cache = binary.AppendUvarint(cache, uint64(len(header)))
	cache = append(cache, rar5TestBlock(file...)...)
	switch fault {
	case "cache flags":
		cache[0] = 1
	case "cache length":
		cache[3]--
	case "cached header CRC":
		cache[4]++
	}
	cache = rar5TestBlock(cache...)
	switch fault {
	case "structure CRC":
		cache[0]++
	case "overlong structure size":
		raw := append([]byte{cache[4] | 0x80, 0x80, 0x80, 0}, cache[5:]...)
		cache = append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(raw)), raw...)
	case "duplicate structure":
		cache = append(cache, cache...)
	case "truncated structure":
		cache = cache[:len(cache)-1]
	}
	n := byte(len(cache))
	service := []byte{3, 6, n, 0, n, 0, 0x80, 0, 1, 2, 'Q', 'O'}
	switch fault {
	case "compressed":
		service[7] = 1
	case "unsupported service flags":
		service[1] |= 8
	case "unknown host":
		service[8] = 2
	case "file flags":
		service[3] = 1
	case "size mismatch":
		service[4]++
	case "recovery service":
		copy(service[10:], "RR")
	case "encrypted service":
		service = withEncryption(service)
	case "service extra":
		service[1] |= 1
		service = slices.Concat(service[:2], []byte{2}, service[2:], []byte{1, 7})
	}
	service = rar5TestBlock(service...)
	switch fault {
	case "service CRC":
		service[0]++
	case "duplicate service":
		service = slices.Concat(service, cache, service)
	case "absent service":
		service, cache = nil, nil
	}
	return slices.Concat([]byte("Rar!\x1a\x07\x01\x00"), main, header, payload, service, cache, rar5TestBlock(5, 4, more))
}

func TestRAR5QuickOpenStoredRelease(t *testing.T) {
	video := quickOpenVideo()
	volumes := make([][]byte, 3)
	for i := range volumes {
		volumes[i] = quickOpenVolume(video, i, "")
	}
	source, nzb := fixtureVolumeNZB(volumes)
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	r, err := lib.Add(t.Context(), nzb)
	if err != nil {
		t.Fatalf("stored Quick Open admission: %s (%v)", RejectionReason(err), err)
	}
	slices.Sort(source.calls)
	want := []string{"1-1@test", "1-5@test", "2-1@test", "2-5@test", "3-1@test", "3-5@test"}
	if !slices.Equal(source.calls, want) {
		t.Fatalf("expected only volume endpoints, got %v", source.calls)
	}
	if len(r.Files) != 1 || r.Files[0].Name != "fixture.mkv" || r.Files[0].Size != int64(len(video)) {
		t.Fatalf("unexpected files: %+v", r.Files)
	}
	for _, span := range [][2]int{{1536, 19}, {1017, 16}, {2046, 5}, {0, len(video)}} {
		off, length := span[0], span[1]
		buf := make([]byte, length)
		n, err := lib.ReadAt(t.Context(), r.Files[0], buf, int64(off))
		if err != nil || n != length || !bytes.Equal(buf, video[off:off+length]) {
			t.Fatalf("read at %d: %d bytes, error %v", off, n, err)
		}
	}
}

func TestRAR5QuickOpenInvalid(t *testing.T) {
	video := quickOpenVideo()
	for _, fault := range []string{
		"duplicate locator", "zero locator", "wrong locator", "recovery locator",
		"wrong cache offset", "different cached name", "cache flags", "cache length",
		"cached header CRC", "structure CRC", "duplicate structure", "truncated structure",
		"compressed", "size mismatch", "recovery service", "service extra",
		"unsupported service flags", "unknown host", "file flags", "overlong structure size",
		"service CRC", "duplicate service", "absent service", "encrypted service", "encrypted member",
	} {
		t.Run(fault, func(t *testing.T) {
			first, last := rarTestEndpoints(quickOpenVolume(video, 1, fault))
			if _, err := parseRARVolume(first, last, 1, 3); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("accepted %s: %v", fault, err)
			}
		})
	}
	first, last := rarTestEndpoints(quickOpenVolume(video, 1, ""))
	if _, err := parseRARVolume(first, last, 2, 4); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("accepted wrong volume number: %v", err)
	}
}

func TestRAR5QuickOpenRequiresCompleteTailArticle(t *testing.T) {
	video := quickOpenVideo()
	volumes := make([][]byte, 3)
	for i := range volumes {
		volumes[i] = quickOpenVolume(video, i, "")
	}
	// The last article only covers the end block and part of the cache.
	source, nzb := fixtureVolumeNZBWithStride(volumes, 224)
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Add(t.Context(), nzb); !errors.Is(err, ErrUnsupported) ||
		!slices.Equal(source.calls, []string{"1-1@test", "1-6@test"}) {
		t.Fatalf("short tail: %v, fetches %v", err, source.calls)
	}
}

func TestRAR5PreallocatedLocators(t *testing.T) {
	// Older non-QO volumes may reserve multiple unused service offsets.
	main := []byte{1, 1, 13, 1, 3, 1, 1, 0, 3, 1, 2, 0, 4, 1, 3, 0, 0}
	file := append([]byte{2, 0x12, 4, 0, 8, 0, 0, 0, 5}, "a.mkv"...)
	a := rar5TestVolume(main, file, []byte("abcd"), []byte{5, 4, 1})
	m, err := parseRARVolume(a, a, 0, 2)
	if err != nil || m.length != 4 || string(a.Data[m.offset:m.offset+m.length]) != "abcd" {
		t.Fatalf("preallocated locators: %+v, %v", m, err)
	}

	// Check the locator rejection itself so a missing service cannot mask it.
	for _, pair := range [][2]byte{{0, 42}, {42, 0}, {42, 42}} {
		extra := rar5Bytes{3, 1, 1, pair[0], 3, 1, 1, pair[1]}
		if extra.validExtras(1, &rar5Extras{}) {
			t.Errorf("accepted duplicate locator offsets %v", pair)
		}
	}
}
