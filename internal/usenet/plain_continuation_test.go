package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
)

func plainContinuationFixture(data []byte, stride int, ext string) (*stubSource, record) {
	source := &stubSource{articles: map[string]Article{}}
	r := record{Name: "video" + ext}
	total := (len(data) + stride - 1) / stride
	for pos := 0; pos < len(data); pos += stride {
		index := len(r.IDs) + 1
		id := strconv.Itoa(index) + "@test"
		r.IDs = append(r.IDs, id)
		source.articles[id] = Article{Data: data[pos:min(pos+stride, len(data))], Begin: int64(pos),
			Size: int64(len(data)), Part: index, Total: total}
	}
	return source, r
}

func TestTaggedPlainContinuation(t *testing.T) {
	mkvSource, _ := directTaggedFixture(".mkv")
	mkv := append(append([]byte(nil), mkvSource.articles["head@test"].Data...), []byte("tail")...)
	mp4 := append(directMP4Metadata("avc1", true), []byte("data")...)
	// A top-level free box skips two unneeded articles before moov.
	stride := (len(mp4) + 2) / 3
	free := make([]byte, 3*stride)
	binary.BigEndian.PutUint32(free, uint32(len(free)))
	copy(free[4:], "free")
	sparse := bytes.Join([][]byte{mp4[:16], free, mp4[16:]}, nil)
	for _, tc := range []struct {
		name, ext string
		data      []byte
		stride    int
		alter     func(*stubSource)
		want      error
		calls     string
	}{
		{"split Tracks", ".mkv", mkv, 23, nil, nil, "1@test,3@test,2@test"},
		{"split Cluster header", ".mkv", mkv, 42, nil, nil, "1@test,2@test"},
		{"sparse MP4 metadata", ".mp4", sparse, stride, nil, nil, "1@test,6@test,4@test,5@test"},
		{"split MP4 metadata", ".mp4", mp4, (len(mp4) - 1) / 2, nil, nil, "1@test,3@test,2@test"},
		{"invalid continuation yEnc geometry", ".mkv", mkv, 22, func(s *stubSource) {
			a := s.articles["2@test"]
			a.Begin++
			s.articles["2@test"] = a
		}, ErrUnsupported, "1@test,3@test,2@test"},
		{"missing continuation", ".mkv", mkv, 22, func(s *stubSource) {
			delete(s.articles, "2@test")
		}, io.ErrUnexpectedEOF, "1@test,3@test,2@test"},
		{"two missing parts then verified tail", ".mkv", mkv, 14, nil, nil, "1@test,4@test,2@test,3@test"},
		{"three missing parts", ".mkv", mkv, 10, nil, ErrUnsupported, "1@test,5@test,2@test,3@test"},
		{"wrong second continuation", ".mkv", mkv, 14, func(s *stubSource) {
			a := s.articles["3@test"]
			a.Part--
			s.articles["3@test"] = a
		}, ErrUnsupported, "1@test,4@test,2@test,3@test"},
		{"invalid track metadata", ".mkv", bytes.Replace(mkv, []byte("V_CODEC"), []byte("A_CODEC"), 1), 22, nil, ErrUnsupported, "1@test,3@test,2@test"},
		{"protected sample", ".mp4", append(directMP4Metadata("encv", true), []byte("data")...), len(mp4)/2 + 50, nil, ErrUnsupported, "1@test,2@test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := plainContinuationFixture(tc.data, tc.stride, tc.ext)
			if tc.alter != nil {
				tc.alter(s)
			}
			lib, err := Open(t.TempDir(), s)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = lib.probe(t.Context(), &r, nzbAdmission{verifyPlain: true})
			if !errors.Is(err, tc.want) {
				t.Fatalf("probe error = %v, want %v", err, tc.want)
			}
			if calls := strings.Join(s.calls, ","); calls != tc.calls {
				t.Fatalf("fetches = %s, want %s", calls, tc.calls)
			}
		})
	}
}

func continuationNZB(r record) []byte {
	var xml strings.Builder
	fmt.Fprintf(&xml, `<nzb><file subject="%s"><segments>`, r.Name)
	for i, id := range r.IDs {
		fmt.Fprintf(&xml, `<segment number="%d">%s</segment>`, i+1, id)
	}
	xml.WriteString("</segments></file></nzb>")
	return []byte(passwordTagged(xml.String()))
}

func TestPlainContinuationSeeks(t *testing.T) {
	for _, ext := range []string{".mkv", ".mp4"} {
		t.Run(ext, func(t *testing.T) {
			head, _ := directTaggedFixture(ext)
			video := append(bytes.Clone(head.articles["head@test"].Data), "data"...)
			stride := (len(video) + 3) / 4
			source, r := plainContinuationFixture(video, stride, ext)
			dir := t.TempDir()
			l, err := Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			release, err := l.Add(t.Context(), continuationNZB(r))
			if err != nil {
				t.Fatal(err)
			}
			if calls := strings.Join(source.calls, ","); calls != "1@test,4@test,2@test,3@test" ||
				len(source.checks) != 1 || strings.Join(source.checks[0], ",") != strings.Join(r.IDs, ",") {
				t.Fatalf("unexpected probes: %s, STAT: %v", calls, source.checks)
			}
			l, err = Open(dir, source)
			if err != nil || l.Get(release.ID) == nil {
				t.Fatalf("reload: %v", err)
			}
			for _, off := range []int{stride*2 - 1, 0, stride - 2, stride*3 - 1} {
				want := video[off:min(off+2*stride+2, len(video))]
				got := make([]byte, len(want))
				if n, err := l.ReadAt(t.Context(), l.Get(release.ID).Files[0], got, int64(off)); err != nil || n != len(got) || !bytes.Equal(got, want) {
					t.Fatalf("seek at %d: read %d, error %v", off, n, err)
				}
			}
		})
	}
}

func TestPlainContinuationByteLimit(t *testing.T) {
	head, _ := directTaggedFixture(".mkv")
	metadata := head.articles["head@test"].Data
	at := bytes.Index(metadata, []byte("\x16\x54\xae\x6b"))
	// Insert a definite Void before Tracks, pushing metadata into part 3.
	video := append(bytes.Clone(metadata[:at]), 0xec)
	video = binary.BigEndian.AppendUint32(video, 0x10000000|1<<20)
	video = append(video, make([]byte, 1<<20)...)
	video = append(video, metadata[at:]...)
	video = append(video, make([]byte, 1<<20)...)
	for _, stride := range []int{512 << 10, (512 << 10) + 1} {
		source, r := plainContinuationFixture(video, stride, ".mkv")
		l, err := Open(t.TempDir(), source)
		if err != nil {
			t.Fatal(err)
		}
		release, err := l.Add(t.Context(), continuationNZB(r))
		if stride == 512<<10 {
			if err != nil || release == nil || len(source.calls) != 4 {
				t.Fatalf("at limit: %v, fetches %v", err, source.calls)
			}
		} else if release != nil || RejectionReason(err) != reasonPlainVideo || len(source.calls) != 3 || len(source.checks) != 0 || len(l.List()) != 0 {
			t.Fatalf("over limit: %v, fetches %v", err, source.calls)
		}
	}
}

type continuationSource struct {
	*stubSource
	fetch func(context.Context, string) (Article, error)
}

func (s continuationSource) Fetch(ctx context.Context, id string) (Article, error) {
	return s.fetch(ctx, id)
}

func TestPlainContinuationStopsOnFailure(t *testing.T) {
	for _, fault := range []string{"canceled", "bad CRC", "geometry", "malformed"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			head, _ := directTaggedFixture(".mkv")
			video := append(bytes.Clone(head.articles["head@test"].Data), "tail"...)
			if fault == "malformed" {
				video[16] = 0
			}
			source, r := plainContinuationFixture(video, 14, ".mkv")
			fetch := source.Fetch
			switch fault {
			case "canceled":
				fetch = func(ctx context.Context, id string) (Article, error) {
					a, err := source.Fetch(ctx, id)
					if id == "2@test" {
						cancel()
					}
					return a, err
				}
			case "bad CRC":
				addr, roots, requests := articleServer(t)
				provider, err := newProvider(ctx, addr, "reader", "fixture", DefaultProviderConnections, roots)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = provider.Close() })
				fetch = func(ctx context.Context, id string) (Article, error) {
					if id == "3@test" {
						return provider.Fetch(ctx, "invalid@test")
					}
					return source.Fetch(ctx, id)
				}
				defer func() {
					if requests.Load() != 1 {
						t.Errorf("CRC probes = %d", requests.Load())
					}
				}()
			case "geometry":
				a := source.articles["3@test"]
				a.Begin++
				source.articles["3@test"] = a
			}
			l, err := Open(t.TempDir(), continuationSource{source, fetch})
			if err != nil {
				t.Fatal(err)
			}
			release, err := l.Add(ctx, continuationNZB(r))
			if err == nil || release != nil || len(l.List()) != 0 || len(source.checks) != 0 {
				t.Fatalf("invalid proof reached STAT or catalog: %v", err)
			}
			switch fault {
			case "canceled":
				if !errors.Is(err, context.Canceled) || len(source.calls) != 3 {
					t.Fatalf("cancellation: %v, calls %v", err, source.calls)
				}
			case "bad CRC":
				if !strings.Contains(err.Error(), "probe continuation article") || errors.Is(err, ErrUnsupported) {
					t.Fatalf("lost provider failure: %v", err)
				}
			case "geometry":
				checkDetail(t, err, reasonBoundaryGeometry, "")
			case "malformed":
				checkDetail(t, err, reasonPlainVideo, "")
				if len(source.calls) != 3 {
					t.Fatalf("continued after format error: %v", source.calls)
				}
			}
		})
	}
}
