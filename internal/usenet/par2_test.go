package usenet

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"
)

func par2TestPacket(kind string, set [16]byte, body []byte) []byte {
	p := make([]byte, 64)
	copy(p, "PAR2\x00PKT")
	copy(p[32:], set[:])
	copy(p[48:], "PAR 2.0\x00"+kind)
	p = append(p, body...)
	for len(p)%4 != 0 {
		p = append(p, 0)
	}
	binary.LittleEndian.PutUint64(p[8:], uint64(len(p)))
	sum := md5.Sum(p[32:])
	copy(p[16:], sum[:])
	return p
}

// Build the file ID before the packet writer adds alignment padding.
func par2TestBodies(name string, video []byte) (main, desc []byte) {
	full := md5.Sum(video)
	prefix := md5.Sum(video[:min(len(video), 16<<10)])
	key := binary.LittleEndian.AppendUint64(prefix[:], uint64(len(video)))
	key = append(key, name...)
	id := md5.Sum(key)
	desc = append(id[:], full[:]...)
	desc = append(desc, key...)
	main = binary.LittleEndian.AppendUint64(nil, 16<<10)
	main = binary.LittleEndian.AppendUint32(main, 1)
	return append(main, id[:]...), desc
}

func par2TestSet(main, desc []byte) []byte {
	set := md5.Sum(main)
	return bytes.Join([][]byte{
		par2TestPacket("Main", set, main),
		par2TestPacket("FileDesc", set, desc),
		par2TestPacket("Creator", set, []byte("fixture")),
	}, nil)
}

func par2TestIndex(name string, video []byte) []byte {
	return par2TestSet(par2TestBodies(name, video))
}

func TestPAR2IndexMatch(t *testing.T) {
	for _, name := range []string{"a.mp4", "ab.MKV", "abc.mkv", "abcd.MP4", strings.Repeat("x", 251) + ".mkv"} {
		for _, size := range []int{1, 16383, 16384, 16385} {
			video := bytes.Repeat([]byte{7}, size)
			index, err := parsePAR2Index(par2TestIndex(name, video))
			if err != nil || index.name != name || index.size != int64(size) {
				t.Fatalf("name length %d, size %d: unexpected index, err %v", len(name), size, err)
			}
			n := min(size, 16384)
			if !index.matches(int64(size), video[:n]) || !index.matches(int64(size), video) {
				t.Fatal("complete prefix rejected")
			}
			if index.matches(int64(size+1), video) || index.matches(int64(size), video[:n-1]) {
				t.Fatal("wrong size or incomplete prefix matched")
			}
			video[n-1] ^= 1
			if index.matches(int64(size), video) {
				t.Fatal("changed prefix matched")
			}
		}
	}
	if (par2Index{}).matches(0, nil) {
		t.Fatal("empty index matched")
	}
}

func rejectPAR2(t *testing.T, data []byte) {
	t.Helper()
	if index, err := parsePAR2Index(data); !errors.Is(err, ErrUnsupported) || index.name != "" || index.size != 0 || index.checks != nil {
		t.Fatalf("bad index returned metadata or unexpected error: %v", err)
	}
}

func TestPAR2IndexRejectNames(t *testing.T) {
	for _, name := range []string{"", ".mkv", "../x.mkv", "/x.mkv", "a/b.mkv", `a\b.mkv`, "a:b.mp4",
		"x.avi", "x.rar", "é.mkv", "x\x00y.mkv", "x\ny.mkv", " x.mkv", "x.mkv ",
		"show.SAMPLE.mkv", "sample.mp4", "clip.[Sample].mkv", strings.Repeat("a", 252) + ".mkv"} {
		rejectPAR2(t, par2TestIndex(name, []byte("data")))
	}
}

func TestPAR2IndexRejectFraming(t *testing.T) {
	index := par2TestIndex("movie.mkv", []byte("data"))
	for n := range len(index) {
		rejectPAR2(t, index[:n])
	}
	for i := range index {
		bad := bytes.Clone(index)
		bad[i] ^= 1
		rejectPAR2(t, bad)
	}
	for _, size := range []uint64{0, 60, 64, 91, 1 << 63, ^uint64(0)} {
		bad := bytes.Clone(index)
		binary.LittleEndian.PutUint64(bad[8:], size)
		rejectPAR2(t, bad)
	}
	rejectPAR2(t, append(index, 0, 0, 0, 0))
}

func TestPAR2IndexRejectInconsistentMetadata(t *testing.T) {
	main, desc := par2TestBodies("x.mkv", []byte("video"))
	for _, slice := range []uint64{0, 7} {
		bad := bytes.Clone(main)
		binary.LittleEndian.PutUint64(bad, slice)
		rejectPAR2(t, par2TestSet(bad, desc))
	}
	for _, count := range []uint32{0, 2} {
		bad := bytes.Clone(main)
		binary.LittleEndian.PutUint32(bad[8:], count)
		rejectPAR2(t, par2TestSet(bad, desc))
	}
	rejectPAR2(t, par2TestSet(append(bytes.Clone(main), main[12:]...), desc))
	rejectPAR2(t, par2TestSet(main[:24], desc))
	rejectPAR2(t, par2TestSet(main, desc[:52]))
	rejectPAR2(t, par2TestSet(main, append(bytes.Clone(desc), 0, 0, 0, 0)))
	rejectPAR2(t, par2TestIndex("x.mkv", nil))
	for _, i := range []int{0, 16, 32, 48, 56} {
		bad := bytes.Clone(desc)
		bad[i] ^= 1
		rejectPAR2(t, par2TestSet(main, bad))
	}
	// The Main and descriptor agree on this ID, but it includes illegal padding.
	padded := append(bytes.Clone(desc[32:]), 0, 0, 0)
	wrongID := md5.Sum(padded)
	copy(main[12:], wrongID[:])
	copy(desc, wrongID[:])
	rejectPAR2(t, par2TestSet(main, desc))
}

func TestPAR2IndexPacketSet(t *testing.T) {
	video := bytes.Repeat([]byte{3}, 16<<10)
	main, desc := par2TestBodies("file.mkv", video)
	set := md5.Sum(main)
	part := md5.Sum(video)
	checks := append(bytes.Clone(desc[:16]), part[:]...)
	checks = binary.LittleEndian.AppendUint32(checks, crc32.ChecksumIEEE(video))
	packet := func(kind string, body []byte) []byte { return par2TestPacket(kind, set, body) }
	m, d, c, f := packet("Main", main), packet("FileDesc", desc), packet("Creator", []byte("client")), packet("IFSC", checks)
	join := func(p ...[]byte) []byte { return bytes.Join(p, nil) }
	if index, err := parsePAR2Index(join(f, c, d, m)); err != nil || !index.matches(int64(len(video)), video) {
		t.Fatalf("out-of-order index with IFSC: %v", err)
	}
	for _, bad := range [][]byte{join(m, d), join(d, c), join(c, m), join(m, c, par2TestPacket("FileDesc", [16]byte{}, desc))} {
		rejectPAR2(t, bad)
	}
	for _, extra := range [][]byte{m, d, c, join(f, f), packet("UniFileN", desc), packet("RecvSlic", video),
		packet("Unknown", nil), packet("IFSC", checks[:16]), packet("IFSC", checks[:32]),
		packet("IFSC", append(bytes.Clone(checks), checks[16:]...)), packet("IFSC", make([]byte, len(checks)))} {
		rejectPAR2(t, join(m, d, c, extra))
	}
	for _, bad := range []string{"", "    ", "\x00\x00\x00\x00", "bad\x00creator", "non-ascii\xff", "text\x00\x00\x00\x00"} {
		rejectPAR2(t, join(m, d, packet("Creator", []byte(bad))))
	}
	wrongSet := [16]byte{1}
	rejectPAR2(t, join(par2TestPacket("Main", wrongSet, main), par2TestPacket("FileDesc", wrongSet, desc), par2TestPacket("Creator", wrongSet, []byte("test"))))
	room := (1 << 20) - len(m) - len(d) - 64
	if _, err := parsePAR2Index(join(m, d, packet("Creator", bytes.Repeat([]byte{'a'}, room)))); err != nil {
		t.Fatalf("index at byte limit: %v", err)
	}
	rejectPAR2(t, join(m, d, packet("Creator", bytes.Repeat([]byte{'a'}, room+1))))
}

func TestPAR2IndexSliceLimit(t *testing.T) {
	// Four-byte slices avoid a large fixture at the PAR2 input slice limit.
	const size = 32768 * 4
	for _, n := range []int{size - 1, size, size + 1} {
		main, desc := par2TestBodies("test.mkv", make([]byte, n))
		binary.LittleEndian.PutUint64(main, 4)
		data := par2TestSet(main, desc)
		if n > size {
			rejectPAR2(t, data)
		} else if _, err := parsePAR2Index(data); err != nil {
			t.Fatalf("valid slice count at length %d rejected: %v", n, err)
		}
	}
}

func TestPAR2IndexUnrepresentableSize(t *testing.T) {
	main, desc := par2TestBodies("test.mkv", []byte("video"))
	binary.LittleEndian.PutUint64(main, 1<<62)
	binary.LittleEndian.PutUint64(desc[48:], 1<<63)
	id := md5.Sum(desc[32:])
	copy(main[12:], id[:])
	copy(desc, id[:])
	rejectPAR2(t, par2TestSet(main, desc))
}

func par2TestChecks(desc, video []byte, slice int) []byte {
	checks := bytes.Clone(desc[:16])
	for off := 0; off < len(video); off += slice {
		data := make([]byte, slice)
		copy(data, video[off:])
		sum := md5.Sum(data)
		checks = append(checks, sum[:]...)
		checks = binary.LittleEndian.AppendUint32(checks, crc32.ChecksumIEEE(data))
	}
	return checks
}

// These packets have valid packet checksums but contradict a slice covered
// by the verified prefix. No additional article is needed to detect this.
func TestPAR2IndexSliceEvidence(t *testing.T) {
	for _, tc := range []struct{ size, slice int }{
		{16385, 16384}, {16385, 4096}, {4097, 4096}, {32769, 32768},
	} {
		video := bytes.Repeat([]byte{9}, tc.size)
		main, desc := par2TestBodies("test.mkv", video)
		binary.LittleEndian.PutUint64(main, uint64(tc.slice))
		checks := par2TestChecks(desc, video, tc.slice)
		available := min(tc.size, max(tc.slice, 16384))
		matches := func() bool {
			b := append(par2TestSet(main, desc), par2TestPacket("IFSC", md5.Sum(main), checks)...)
			i, err := parsePAR2Index(b)
			return err == nil && i.matches(int64(len(video)), video[:available])
		}
		if !matches() {
			t.Fatal("valid slice evidence rejected")
		}
		last := (available - 1) / tc.slice
		for _, offset := range []int{16 + 20*last, 32 + 20*last} {
			checks[offset] ^= 1
			if matches() {
				t.Errorf("contradictory slice checksum accepted for slice size %d", tc.slice)
			}
			checks[offset] ^= 1
		}
	}
}

func TestPAR2IndexRejectExcessivePadding(t *testing.T) {
	video := []byte("tiny")
	main, desc := par2TestBodies("test.mkv", video)
	binary.LittleEndian.PutUint64(main, 1<<62)
	checks := append(bytes.Clone(desc[:16]), make([]byte, 20)...)
	data := append(par2TestSet(main, desc), par2TestPacket("IFSC", md5.Sum(main), checks)...)
	if i, err := parsePAR2Index(data); err == nil && i.matches(int64(len(video)), video) {
		t.Fatal("accepted excessively padded final slice")
	}
}

func TestPAR2IndexWholeArticleEvidence(t *testing.T) {
	video := bytes.Repeat([]byte{1}, par2PrefixBytes+1)
	index, err := parsePAR2Index(par2TestIndex("video.mkv", video))
	if err != nil {
		t.Fatal(err)
	}
	video[par2PrefixBytes] ^= 1
	size := int64(len(video))
	if !index.matches(size, video[:par2PrefixBytes]) {
		t.Fatal("prefix should match when the rest is unavailable")
	}
	if index.matches(size, video) {
		t.Fatal("complete first article contradicted file checksum")
	}
}

// Keep the descriptor and file data intact. Recompute the packet checksum
// after changing just a slice hash or CRC in the verified endpoints.
func TestPAR2EndpointSliceEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		size, stride, slice, bad int
		wantCalls                string
	}{
		{"split across two articles", 22000, 18000, 4096, 4, "index@test,1@test,2@test"},
		{"whole slice in third article", 41000, 16384, 4096, 8, "index@test,1@test,3@test"},
		{"padded final slice in third article", 41000, 16384, 4096, 10, "index@test,1@test,3@test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video := make([]byte, tc.size)
			copy(video, opaqueVideo())
			s, nzb := opaqueFixture("video.mkv", video, tc.stride)
			l, err := Open(t.TempDir(), s)
			if err != nil {
				t.Fatal(err)
			}
			l.EnableObfuscatedIdentification()
			main, desc := par2TestBodies("video.mkv", video)
			binary.LittleEndian.PutUint64(main, uint64(tc.slice))
			checks := par2TestChecks(desc, video, tc.slice)
			for _, field := range []int{0, 16, -1} {
				body := bytes.Clone(checks)
				if field >= 0 {
					body[16+20*tc.bad+field] ^= 1
				}
				index := append(par2TestSet(main, desc), par2TestPacket("IFSC", md5.Sum(main), body)...)
				s.articles["index@test"] = Article{Data: index, Size: int64(len(index)), Part: 1}
				s.calls = nil
				r, err := l.Add(t.Context(), []byte(nzb))
				if got := strings.Join(s.calls, ","); got != tc.wantCalls {
					t.Fatalf("provider calls %s, want %s", got, tc.wantCalls)
				}
				if field < 0 {
					if err != nil || r == nil {
						t.Fatalf("valid index: %v", err)
					}
				} else {
					checkDetail(t, err, reasonNZBNoVideo, string(detailOpaque))
					if r != nil || len(s.checks) != 0 || len(l.List()) != 0 {
						t.Fatal("contradictory slice reached availability or publication")
					}
				}
			}
		})
	}
}
