package usenet

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"hash/crc32"
	"regexp"
)

const (
	maxPAR2IndexBytes = 1 << 20
	par2PrefixBytes   = 16 << 10
)

// This narrow identification path also rejects sample tags enclosed by
// punctuation such as brackets, beyond the usual posted-name separators.
var par2Sample = regexp.MustCompile(`(?i)(^|[^a-z0-9])sample([^a-z0-9]|$)`)

type par2Index struct {
	name      string
	size      int64
	prefix    [md5.Size]byte
	full      [md5.Size]byte
	sliceSize uint64
	checks    []byte
}

// matches compares only the prefix supplied by the caller, starting at byte
// zero. PAR2 checksums are format checks. Media and article geometry still
// need independent verification before accepting the name.
func (i par2Index) matches(size int64, verifiedPrefix []byte) bool {
	n := min(size, par2PrefixBytes)
	if size <= 0 || size != i.size || int64(len(verifiedPrefix)) < n || md5.Sum(verifiedPrefix[:n]) != i.prefix {
		return false
	}
	available := min(int64(len(verifiedPrefix)), size, MaxArticleBytes)
	if available == size && size > par2PrefixBytes && md5.Sum(verifiedPrefix[:size]) != i.full {
		return false
	}
	return i.matchesSlices(verifiedPrefix[:available], nil)
}

// matchesSlices checks the prefix first, then only newly covered slices
// when the verified last article arrives. A slice spanning both articles
// is complete only if the two ranges touch. Never fetch across a gap.
func (i par2Index) matchesSlices(first, last []byte) bool {
	headEnd := uint64(len(first))
	tailStart := uint64(i.size) - uint64(len(last))
	for pos := 0; pos < len(i.checks); pos += 20 {
		// The parser checked the slice count. Bound the last slice by
		// the file length before adding an untrusted slice size.
		start := uint64(pos/20) * i.sliceSize
		end := start + min(i.sliceSize, uint64(i.size)-start)
		if last == nil {
			if end > headEnd {
				break
			}
		} else if end <= headEnd || (headEnd < tailStart && start < tailStart) {
			continue // already checked or includes unverified bytes
		}

		padding := i.sliceSize - (end - start)
		if padding > par2PrefixBytes {
			return false
		}
		sum := md5.New()
		var crc uint32
		write := func(part []byte) {
			_, _ = sum.Write(part)
			crc = crc32.Update(crc, crc32.IEEETable, part)
		}
		if start < headEnd {
			write(first[start:min(end, headEnd)])
		}
		if end > tailStart {
			write(last[max(start, tailStart)-tailStart : end-tailStart])
		}
		if padding > 0 {
			write(make([]byte, padding))
		}
		checks := i.checks[pos : pos+20]
		var digest [md5.Size]byte
		if !bytes.Equal(sum.Sum(digest[:0]), checks[:16]) || crc != binary.LittleEndian.Uint32(checks[16:]) {
			return false
		}
	}
	return true
}

// matchesPair checks the whole file when the two verified endpoints cover
// it exactly. Stream both buffers in order without joining or fetching them.
func (i par2Index) matchesPair(first, last []byte) bool {
	sum := md5.New()
	_, _ = sum.Write(first)
	_, _ = sum.Write(last)
	return bytes.Equal(sum.Sum(nil), i.full[:])
}

// parsePAR2Index accepts a single-file subset of the PAR2 v2.0 format.
// Each allowed packet can occur once, bounding the walk to four packets.
// The index supplies a name only. Never accept recovery data, alternative
// names, other sets or additional files, even non-recoverable ones.
func parsePAR2Index(data []byte) (par2Index, error) {
	const header = 64
	if len(data) < header || len(data) > maxPAR2IndexBytes {
		return par2Index{}, ErrUnsupported
	}
	set := [16]byte(data[32:48])
	var main, desc, ifsc []byte
	var creator bool
	for len(data) != 0 {
		if len(data) < header || string(data[:8]) != "PAR2\x00PKT" {
			return par2Index{}, ErrUnsupported
		}
		n := binary.LittleEndian.Uint64(data[8:16])
		if n <= header || n%4 != 0 || n > uint64(len(data)) {
			return par2Index{}, ErrUnsupported
		}
		p := data[:n]
		data = data[n:]
		if [16]byte(p[32:48]) != set || md5.Sum(p[32:]) != [16]byte(p[16:32]) {
			return par2Index{}, ErrUnsupported
		}
		body := p[header:]
		switch string(p[48:64]) {
		case "PAR 2.0\x00Main\x00\x00\x00\x00":
			if main != nil || len(body) != 28 || binary.LittleEndian.Uint32(body[8:12]) != 1 || md5.Sum(body) != set {
				return par2Index{}, ErrUnsupported
			}
			main = body
		case "PAR 2.0\x00FileDesc":
			if desc != nil || len(body) < 60 || len(body) > 56+256 {
				return par2Index{}, ErrUnsupported
			}
			desc = body
		case "PAR 2.0\x00IFSC\x00\x00\x00\x00":
			if ifsc != nil || len(body) < 36 || (len(body)-16)%20 != 0 {
				return par2Index{}, ErrUnsupported
			}
			ifsc = body
		case "PAR 2.0\x00Creator\x00":
			if creator || len(bytes.TrimSpace(par2Text(body))) == 0 {
				return par2Index{}, ErrUnsupported
			}
			creator = true
		default:
			return par2Index{}, ErrUnsupported
		}
	}
	if main == nil || desc == nil || !creator || !bytes.Equal(main[12:], desc[:16]) {
		return par2Index{}, ErrUnsupported
	}

	// The file ID covers the prefix checksum, little-endian length and
	// original ASCII name, excluding alignment padding.
	raw := par2Text(desc[56:])
	name, err := checkVideoName(string(raw))
	if err != nil || name == "" || par2Sample.MatchString(name) ||
		md5.Sum(desc[32:56+len(raw)]) != [16]byte(desc[:16]) {
		return par2Index{}, ErrUnsupported
	}
	size := int64(binary.LittleEndian.Uint64(desc[48:56]))
	prefix := [16]byte(desc[32:48])
	if size <= 0 || (size <= par2PrefixBytes && [16]byte(desc[16:32]) != prefix) {
		return par2Index{}, ErrUnsupported
	}
	slice := binary.LittleEndian.Uint64(main[:8])
	if slice == 0 || slice%4 != 0 {
		return par2Index{}, ErrUnsupported
	}
	// The final slice can be short. Check the table shape without
	// allocating slices or reading file data to verify their checksums.
	count := 1 + (uint64(size)-1)/slice
	if count > 32768 {
		return par2Index{}, ErrUnsupported
	}
	if ifsc != nil && (!bytes.Equal(ifsc[:16], desc[:16]) || uint64((len(ifsc)-16)/20) != count) {
		return par2Index{}, ErrUnsupported
	}
	index := par2Index{name: name, size: size, prefix: prefix, full: [16]byte(desc[16:32])}
	if ifsc != nil {
		index.sliceSize, index.checks = slice, ifsc[16:]
	}
	return index, nil
}

// par2Text accepts printable ASCII with up to three alignment bytes.
func par2Text(field []byte) []byte {
	text := bytes.TrimRight(field, "\x00")
	if len(field)-len(text) > 3 {
		return nil
	}
	for _, c := range text {
		if c < ' ' || c > '~' {
			return nil
		}
	}
	return text
}
