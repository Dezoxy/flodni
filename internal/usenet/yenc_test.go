package usenet

import (
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
	"testing"

	"github.com/javi11/nntppool/v5"
)

// Exercise the actual BODY decoder and the provider cache over loopback TLS.
// Each positive control checks the bytes as well as the zero-based mapping.
func TestProviderYEncEvidence(t *testing.T) {
	const (
		zero        = "\x9d\x0a\xd9\x6d"
		encodedZero = "\xc7\x34\x03\x97"
		single      = "=ybegin line=128 size=4 name=fixture.mkv\r\n"
		multi       = "=ybegin part=2 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=5 end=8\r\n"
		tail        = "=ybegin part=2 total=2 line=128 size=5 name=fixture.mkv\r\n=ypart begin=5 end=5\r\n"
		end         = "\r\n=yend size=4 "
		one         = "\x8f\r\n=yend size=1 part=2 pcrc32=EFDA7A5A"
		abcd        = "\x8b\x8c\x8d\x8e"
	)
	if crc32.ChecksumIEEE([]byte(zero)) != 0 {
		t.Fatal("fixture must have CRC32 zero")
	}
	bytePart := func(part, total, begin, size int64) string {
		return fmt.Sprintf("=ybegin part=%d total=%d line=128 size=%d name=fixture.mkv\r\n=ypart begin=%d end=%d\r\n"+
			"\x8f\r\n=yend size=1 part=%d pcrc32=EFDA7A5A", part, total, size, begin, begin, part)
	}
	cases := []struct {
		name, body string
		want       Article // empty for rejected replies
	}{
		{"single trailer one", single + encodedZero + end + "part=1 crc32=0", Article{Data: []byte(zero), Part: 1, Size: 4}},
		{"single trailer zero", single + encodedZero + end + "part=0 crc32=0", Article{}},
		{"single trailer two", single + encodedZero + end + "part=2 crc32=0", Article{}},
		{"single zero", single + encodedZero + end + "crc32=00000000", Article{Data: []byte(zero), Part: 1, Size: 4}},
		{"short zero", single + encodedZero + end + "crc32=0", Article{Data: []byte(zero), Part: 1, Size: 4}},
		{"padded nonzero", single + abcd + end + "crc32=00ed82cd11", Article{Data: []byte("abcd"), Part: 1, Size: 4}},
		{"single part checksum", single + abcd + end + "pcrc32=ed82cd11", Article{Data: []byte("abcd"), Part: 1, Size: 4}},
		{"part zero", multi + encodedZero + end + "pcrc32=00000000 crc32=a6dc51e5", Article{Data: []byte(zero), Part: 2, Total: 2, Begin: 4, Size: 8}},
		{"one byte tail", tail + one + " crc32=8587d865", Article{Data: []byte("e"), Part: 2, Total: 2, Begin: 4, Size: 5}},
		{"one byte head", bytePart(1, 2, 1, 2), Article{Data: []byte("e"), Part: 1, Total: 2, Size: 2}},
		{"one byte middle", bytePart(2, 3, 2, 3), Article{Data: []byte("e"), Part: 2, Total: 3, Begin: 1, Size: 3}},
		{"one byte last", bytePart(3, 3, 3, 3), Article{Data: []byte("e"), Part: 3, Total: 3, Begin: 2, Size: 3}},
		{"too few preceding bytes", bytePart(3, 3, 2, 2), Article{}},
		{"too few following bytes", bytePart(2, 4, 3, 4), Article{}},
		{"overflowing implied size", bytePart(2, math.MaxInt64, 4, math.MaxInt64), Article{}},
		{"tail no total", strings.Replace(tail, " total=2", "", 1) + one, Article{Data: []byte("e"), Part: 2, Begin: 4, Size: 5}},
		{"zero missing", single + encodedZero + end, Article{}},
		{"zero empty", single + encodedZero + end + "crc32=", Article{}},
		{"zero malformed", single + encodedZero + end + "crc32=g00000000", Article{}},
		{"zero corrupt", single + abcd + end + "crc32=00000000", Article{}},
		{"zero wrong checksum", multi + encodedZero + end + "pcrc32=00000001", Article{}},
		{"part missing", multi + encodedZero + end + "crc32=00000000", Article{}},
		{"part malformed", multi + abcd + end + "pcrc32=zzzzzzzz crc32=ed82cd11", Article{}},
		{"overflow", single + abcd + end + "crc32=1ed82cd11", Article{}},
		{"duplicate checksum", single + abcd + end + "crc32=ed82cd11 crc32=00000000", Article{}},
		{"zero contradictory", single + encodedZero + end + "pcrc32=00000000 crc32=00000001", Article{}},
		{"single contradictory total", strings.Replace(single, "line=", "total=2 line=", 1) + encodedZero + end + "crc32=0", Article{}},
		{"same span contradictory", "=ybegin part=1 total=1 line=128 size=4 name=fixture.mkv\r\n=ypart begin=1 end=4\r\n" + encodedZero + end + "pcrc32=0 crc32=1", Article{}},
		{"no begin first part", "=ybegin part=1 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart end=4\r\n" + abcd + end + "pcrc32=ed82cd11", Article{}},
		{"no trailer", single + encodedZero, Article{}},
		{"bare trailer then valid", single + encodedZero + "\r\n=yend" + end + "crc32=00000000", Article{}},
		{"unknown control then valid", single + encodedZero + "\r\n=ybad data" + end + "crc32=00000000", Article{}},
		{"duplicate trailer", single + encodedZero + end + "crc32=00000000" + end + "crc32=00000001", Article{}},
		{"tail duplicate end", strings.Replace(tail, "end=5", "end=5 end=6", 1) + one, Article{}},
		{"tail total mismatch", strings.Replace(tail, "total=2", "total=3", 1) + one, Article{}},
		{"tail missing checksum", tail + "\x8f\r\n=yend size=1", Article{}},
		{"tail corrupt", tail + strings.Replace(one, "\x8f", "\x90", 1), Article{}},
		{"tail missing begin", strings.Replace(tail, "begin=5 ", "", 1) + one, Article{}},
		{"tail reversed", strings.Replace(tail, "end=5", "end=4", 1) + one, Article{}},
		{"tail zero span", strings.Replace(tail, "begin=5 end=5", "begin=0 end=0", 1) + one, Article{}},
		{"tail past file", strings.Replace(tail, "size=5", "size=4", 1) + one, Article{}},
		{"tail wrong length", tail + abcd + end + "pcrc32=ed82cd11", Article{}},
		{"tail malformed file checksum", tail + one + " crc32=no", Article{}},
		{"tail missing trailer size", tail + strings.Replace(one, "size=1 ", "", 1), Article{}},
		{"tail malformed total", strings.Replace(tail, "total=2", "total=x", 1) + one, Article{}},
		{"tail wrong trailer size", tail + strings.Replace(one, "size=1", "size=2", 1), Article{}},
		{"tail wrong trailer part", tail + strings.Replace(one, "part=2", "part=1", 1), Article{}},
	}
	replies := make(map[string]string)
	for _, tc := range cases {
		replies["BODY <"+strings.ReplaceAll(tc.name, " ", "-")+"@test>"] = tc.body
	}
	addr, roots, _ := articleServerWithReplies(t, nil, nil, nil, nil, replies)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.ReplaceAll(tc.name, " ", "-") + "@test"
			got, err := p.Fetch(t.Context(), id)
			p.mu.Lock()
			cached := p.cached(id)
			p.mu.Unlock()
			if tc.want.Data == nil {
				if !errors.Is(err, ErrProviderOther) || len(got.Data) != 0 || cached.Data != nil {
					t.Fatalf("invalid article returned %d bytes, err %v, cached %d bytes", len(got.Data), err, len(cached.Data))
				}
				return
			}
			if err != nil || string(got.Data) != string(tc.want.Data) || got.Part != tc.want.Part || got.Total != tc.want.Total ||
				got.Begin != tc.want.Begin || got.Size != tc.want.Size || string(cached.Data) != string(tc.want.Data) {
				t.Fatalf("got %+v, %v, want cached %+v", got, err, tc.want)
			}
		})
	}

	// A declared zero that disagrees with the decoded CRC must also signal
	// a mismatch to a direct pool caller, just like any other declared CRC.
	body, err := p.maintenance.Fetch(t.Context(), nntppool.Req{MessageID: "zero-corrupt@test"})
	if !errors.Is(err, nntppool.ErrCRCMismatch) || body == nil || body.CRCValid {
		t.Fatalf("corrupt payload with explicit zero CRC returned %v", err)
	}
}

// TCP may split the terminator across reads. With or without a trailer the
// decoder must finish exactly one reply and preserve the next status line.
func TestYEncSplitTerminator(t *testing.T) {
	const prefix = "222 0 <body@test>\r\n=ybegin line=128 size=4 name=fixture.mkv\r\n\x8b\x8c\x8d\x8e\r\n"
	const next = "223 0 <next@test>\r\n"
	for _, trailer := range []string{"=yend size=4 crc32=ed82cd11\r\n", ""} {
		reply := prefix + trailer + ".\r\n"
		for split := len(prefix) - 2; split < len(reply); split++ {
			raw := []byte(reply + next)
			var r nntppool.NNTPResponse
			n, done, err := r.Feed(raw[:split], nil)
			if err != nil || done || n < 0 || n > split {
				t.Fatalf("first chunk at %d consumed %d, done %t, err %v", split, n, done, err)
			}
			m, done, err := r.Feed(raw[n:], nil)
			if err != nil || !done || n+m != len(reply) || string(raw[len(reply):]) != next ||
				r.BytesDecoded != 4 || (r.EndSize == 4) != (trailer != "") {
				t.Fatalf("second chunk at %d consumed %d, done %t, err %v", split, m, done, err)
			}
		}
	}
}
