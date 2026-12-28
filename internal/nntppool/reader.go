package nntppool

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"

	"github.com/mnightingale/rapidyenc"
)

// YEncMeta groups yEnc metadata fields available from =ybegin and =ypart headers,
// populated before body decoding begins.
type YEncMeta struct {
	FileName  string
	FileSize  int64
	Part      int64
	PartBegin int64
	PartSize  int64
	Total     int64
}

type NNTPResponse struct {
	BytesDecoded  int
	BytesConsumed int
	Lines         []string
	Format        rapidyenc.Format
	YEnc          YEncMeta
	EndSize       int64
	ExpectedCRC   uint32
	Message       string
	State         rapidyenc.State
	StatusCode    int
	CRC           uint32

	eof          bool
	body         bool
	hasPart      bool
	yencDone     bool // reached =yend or an invalid control record
	hasCrc       bool
	hasEmptyline bool // for article requests has the empty line separating headers and body been seen
	presized     bool // output buffer has already been grown to the announced part size
	onMeta       func(YEncMeta)
	onFirstByte  func()
}

const nntpBody = 222
const nntpArtiicle = 220
const nntpHead = 221
const nntpCapabilities = 101

// maxPresize caps how much a yEnc header is allowed to pre-allocate, so a
// corrupt or hostile size= field cannot force a huge allocation.
const maxPresize = 64 << 20

// Feed consumes raw NNTP protocol bytes from buf, writing any decoded payload bytes to out.
// It returns (bytesConsumedFromBuf, done, error).
func (r *NNTPResponse) Feed(buf []byte, out io.Writer) (consumed int, done bool, err error) {
	if len(buf) > 0 && r.onFirstByte != nil {
		r.onFirstByte()
		r.onFirstByte = nil
	}
	if out == nil {
		out = io.Discard
	}

	n, err := r.decode(buf, out)
	r.BytesConsumed += n
	if err != nil {
		return n, false, err
	}
	if r.eof {
		return n, true, nil
	}
	return n, false, nil
}

func (r *NNTPResponse) decode(buf []byte, out io.Writer) (read int, err error) {
	if r.body && r.Format == rapidyenc.FormatYenc {
		n, err := r.decodeYenc(buf, out)
		if err != nil {
			return int(n), err
		}
		read += int(n)
		buf = buf[n:]
		if r.body || r.eof {
			return int(n), err
		}
	}

	// Line by line processing
	if !r.body {
		var line []byte
		var found bool
		for {
			if line, buf, found = bytes.Cut(buf, []byte("\r\n")); !found {
				break
			}
			read += len(line) + 2

			if bytes.Equal(line, []byte(".")) {
				r.eof = true
				break
			}

			if r.Format == rapidyenc.FormatUnknown {
				if r.StatusCode == 0 && len(line) >= 3 {
					r.Message = string(line)
					r.StatusCode, err = strconv.Atoi(string(line[:3]))
					if err != nil {
						return read, ErrProtocolDesync
					}
					if !isMultiline(r.StatusCode) {
						r.eof = true
						break
					}
					continue
				}
				r.detectFormat(line)
			}

			switch r.Format {
			case rapidyenc.FormatUnknown:
				r.Lines = append(r.Lines, string(line))
			case rapidyenc.FormatYenc:
				r.processYencHeader(line)
				if r.body {
					r.presizeOutput(out)
					n, err := r.decodeYenc(buf, out)
					read += int(n)
					buf = buf[n:]
					if err != nil {
						return read, err
					}
					if r.body || r.eof {
						return read, nil
					}
					// =ypart was encountered, switch to body decoding
				}
			case rapidyenc.FormatUU:
			}
		}
	}

	return read, nil
}

func (r *NNTPResponse) detectFormat(line []byte) {
	if r.StatusCode != nntpBody && r.StatusCode != nntpArtiicle {
		return
	}

	if len(line) == 0 {
		r.hasEmptyline = true
		return
	}

	// YEnc detection
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		r.Format = rapidyenc.FormatYenc
		return
	}

	// UUEncode detection: 60 or 61 chars, starts with 'M'
	if (len(line) == 60 || len(line) == 61) && line[0] == 'M' {
		r.Format = rapidyenc.FormatUU
		return
	}

	// UUEncode alternative header form: "begin "
	if bytes.HasPrefix(line, []byte("begin ")) {
		// Skip leading spaces
		line = bytes.TrimLeft(line[6:], " ")

		// Extract the next token (permission part)
		perms, found := bytes.CutPrefix(line, []byte(" "))
		if !found {
			return
		}

		// Check all characters are between '0' and '7'
		valid := true
		for _, c := range perms {
			if c < '0' || c > '7' {
				valid = false
				break
			}
		}

		if valid {
			r.Format = rapidyenc.FormatUU
		}
		return
	}

	// Remove dot stuffing
	if bytes.HasPrefix(line, []byte("..")) {
		line = line[1:]
	}

	// Multipart UU with a short final part
	if len(line) <= 1 {
		return
	}

	// For Article responses only consider after the headers
	if r.StatusCode != nntpBody && (r.StatusCode != nntpArtiicle || !r.hasEmptyline) {
		return
	}

	first := line[0]
	n := len(line)

	for _, length := range []int{
		decodeUUCharWorkaround(first),
		decodeUUChar(first),
	} {
		if n < length || length <= 0 {
			continue
		}

		body := line[1:length]
		padding := line[length:]

		if !allInASCIIRange(body, 32, 96) || !onlySpaceOrBacktick(padding) {
			continue
		}

		// Probably UU
		r.Format = rapidyenc.FormatUU
		r.body = true
		return
	}
}

func allInASCIIRange(b []byte, lo, hi byte) bool {
	for _, c := range b {
		if c < lo || c > hi {
			return false
		}
	}
	return true
}

func onlySpaceOrBacktick(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '`' {
			return false
		}
	}
	return true
}

func decodeUUCharWorkaround(c byte) int {
	return int(((int(c)-32)&63)*4+5) / 3
}

func decodeUUChar(c byte) int {
	if c == '`' {
		return 0
	}
	return int((c - ' ') & 0x3F)
}

func isMultiline(code int) bool {
	return code == nntpBody || code == nntpArtiicle || code == nntpHead || code == nntpCapabilities
}

func (r *NNTPResponse) decodeYenc(buf []byte, out io.Writer) (n int64, err error) {
	if len(buf) == 0 {
		return 0, nil
	}

	var produced, consumed int
	var end rapidyenc.End

	produced, consumed, end, _ = rapidyenc.DecodeIncremental(buf, buf, &r.State)

	if produced > 0 {
		r.CRC = crc32.Update(r.CRC, crc32.IEEETable, buf[:produced])
		r.BytesDecoded += produced
		if _, werr := out.Write(buf[:produced]); werr != nil {
			return n, werr
		}
	}
	n += int64(consumed)

	switch end {
	case rapidyenc.EndNone:
		if r.State == rapidyenc.StateCRLFEQ {
			// Special case: found "\r\n=" but no more data - might be start of =yend
			r.State = rapidyenc.StateCRLF
			n -= 1 // Back up to allow =yend detection
		}
	case rapidyenc.EndControl:
		// Found "\r\n=y" - likely =yend line, exit body mode
		r.body = false
		n -= 2 // Back up to include "=y" for header processing
	case rapidyenc.EndArticle:
		// The decoder consumed the terminator without a yEnc trailer.
		// It may span buffers, so finish here without rewinding.
		r.body = false
		r.eof = true
	}

	return n, nil
}

// presizeOutput grows a buffered destination to the part size announced by
// =ybegin/=ypart, once, just before body decoding starts. Parts are typically
// ~700KB and a bytes.Buffer would otherwise reach that through a doubling chain
// of intermediate allocations, leaving 2-3x the payload behind as garbage on
// every article.
func (r *NNTPResponse) presizeOutput(out io.Writer) {
	if r.presized {
		return
	}
	r.presized = true

	size := r.YEnc.PartSize
	if size <= 0 || size > maxPresize {
		return
	}

	// readerLoop hands the destination over wrapped so it can be swapped for
	// io.Discard mid-response; unwrap before looking for the buffer.
	if wr, ok := out.(*writerRef); ok {
		out = wr.output()
	}
	if bb, ok := out.(*bytes.Buffer); ok {
		bb.Grow(int(size))
	}
}

func (r *NNTPResponse) processYencHeader(line []byte) {
	// Never let a second control record repair or replace invalid evidence.
	if r.yencDone {
		if bytes.HasPrefix(line, []byte("=y")) {
			r.hasCrc = false
		}
		return
	}
	var err error
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		line = line[len("=ybegin"):]
		r.YEnc.FileName, _ = extractString(line, []byte(" name="))
		line, _, _ = bytes.Cut(line, []byte(" name=")) // names can contain spaces
		if r.YEnc.FileSize != 0 {
			r.yencDone = true
			return
		}
		r.YEnc.FileSize, err = extractInt(line, []byte(" size="))
		if err != nil || r.YEnc.FileSize <= 0 {
			r.yencDone = true
			return
		}
		r.YEnc.Total, err = extractInt(line, []byte(" total="))
		if err != errFieldMissing && (err != nil || r.YEnc.Total <= 0) {
			r.yencDone = true
			return
		}
		if r.YEnc.Part, err = extractInt(line, []byte(" part=")); err == errFieldMissing {
			if r.YEnc.Total > 1 {
				r.yencDone = true
				return
			}
			// Not multi-part, so body starts immediately after =ybegin
			r.body = true
			r.YEnc.PartSize = r.YEnc.FileSize
			if r.onMeta != nil {
				r.onMeta(r.YEnc)
				r.onMeta = nil
			}
		} else if err != nil || r.YEnc.Part <= 0 {
			r.yencDone = true
		}
	} else if bytes.HasPrefix(line, []byte("=ypart ")) {
		// The range is inclusive and 1-based. Validate both endpoints
		// before converting, including when a single byte is announced.
		line = line[len("=ypart"):]
		begin, beginErr := extractInt(line, []byte(" begin="))
		end, endErr := extractInt(line, []byte(" end="))
		// Each preceding and following part needs at least one byte.
		// Compare differences so even an extreme total cannot overflow.
		part, total := r.YEnc.Part, r.YEnc.Total
		if r.hasPart || part <= 0 || beginErr != nil || endErr != nil ||
			begin < part || end < begin || end > r.YEnc.FileSize ||
			(total > 0 && (part > total || total-part > r.YEnc.FileSize-end ||
				(part == total && end != r.YEnc.FileSize))) {
			r.yencDone = true
			return
		}
		r.hasPart = true
		r.body = true
		r.YEnc.PartBegin = begin - 1
		r.YEnc.PartSize = end - r.YEnc.PartBegin
		if r.onMeta != nil {
			r.onMeta(r.YEnc)
			r.onMeta = nil
		}
	} else if bytes.HasPrefix(line, []byte("=yend ")) {
		r.yencDone = true
		line = line[len("=yend"):]
		r.EndSize, err = extractInt(line, []byte(" size="))
		if err != nil || r.EndSize <= 0 || r.EndSize != r.YEnc.PartSize || r.EndSize != int64(r.BytesDecoded) {
			return
		}
		// A single article has no header part number but is part one.
		wantPart := max(1, r.YEnc.Part)
		if part, err := extractInt(line, []byte(" part=")); err != errFieldMissing && (err != nil || part != wantPart) {
			return
		}
		r.ExpectedCRC, r.hasCrc = r.expectedCRC(line)
	} else if bytes.HasPrefix(line, []byte("=y")) {
		// Any such control ends decoding. A later trailer cannot
		// certify a payload interrupted by a malformed record.
		r.yencDone = true
	}
}

// A whole-file CRC cannot certify an individual part. For a single
// article both fields describe the same bytes and must agree if present.
func (r *NNTPResponse) expectedCRC(line []byte) (uint32, bool) {
	part, partErr := extractCRC(line, []byte(" pcrc32="))
	file, fileErr := extractCRC(line, []byte(" crc32="))
	if fileErr != nil && fileErr != errFieldMissing {
		return 0, false
	}
	if !r.hasPart && partErr == errFieldMissing {
		return file, fileErr == nil
	}
	if fileErr == nil && r.YEnc.PartSize == r.YEnc.FileSize && part != file {
		return 0, false
	}
	return part, partErr == nil
}

func extractString(data, substr []byte) (string, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return "", fmt.Errorf("substr not found: %s", substr)
	}

	data = data[start+len(substr):]
	if end := bytes.IndexAny(data, "\x00\r\n"); end != -1 {
		return string(data[:end]), nil
	}

	return string(data), nil
}

var errFieldMissing = errors.New("yEnc field not found")

func numericField(data, substr []byte) (string, error) {
	_, rest, found := bytes.Cut(data, substr)
	if !found {
		return "", errFieldMissing
	}
	if bytes.Contains(rest, substr) {
		return "", strconv.ErrSyntax
	}
	value, _, _ := bytes.Cut(rest, []byte(" "))
	return string(value), nil
}

func extractInt(data, substr []byte) (int64, error) {
	value, err := numericField(data, substr)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(value, 10, 64)
}

// Parse the entire value without truncating overflow or padding empty input.
func extractCRC(data, substr []byte) (uint32, error) {
	value, err := numericField(data, substr)
	if err != nil {
		return 0, err
	}
	crc, err := strconv.ParseUint(value, 16, 32)
	return uint32(crc), err
}
