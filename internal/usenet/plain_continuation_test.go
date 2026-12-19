package usenet

import (
	"errors"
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
		{"split MP4 metadata", ".mp4", mp4, (len(mp4) - 1) / 2, nil, nil, "1@test,3@test,2@test"},
		{"invalid continuation yEnc geometry", ".mkv", mkv, 22, func(s *stubSource) {
			a := s.articles["2@test"]
			a.Begin++
			s.articles["2@test"] = a
		}, ErrUnsupported, "1@test,3@test,2@test"},
		{"missing continuation", ".mkv", mkv, 22, func(s *stubSource) {
			delete(s.articles, "2@test")
		}, io.ErrUnexpectedEOF, "1@test,3@test,2@test"},
		{"two missing parts", ".mkv", mkv, 14, nil, ErrUnsupported, "1@test,4@test,2@test"},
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
