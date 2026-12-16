package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

// Build RAR4 bytes independently of the parser. Each volume carries a single
// stored file block. Split parts carry the packed CRC, the last the file CRC.
func fixtureVolumes() ([]byte, [][]byte) {
	video := make([]byte, 3043)
	for i := range video {
		video[i] = byte(i % 251)
	}
	copy(video, "\x1a\x45\xdf\xa3")
	return video, rar4FixtureVolumes("fixture.mkv", video, 1024, 2048)
}

func rar4FixtureVolumes(name string, video []byte, split ...int) [][]byte {
	le := binary.LittleEndian
	block := func(kind byte, flags uint16, fields []byte) []byte {
		h := []byte{0, 0, kind}
		h = le.AppendUint16(h, flags)
		h = le.AppendUint16(h, uint16(7+len(fields)))
		h = append(h, fields...)
		le.PutUint16(h, uint16(crc32.ChecksumIEEE(h[2:])))
		return h
	}
	var volumes [][]byte
	start := 0
	for i, end := range append(split, len(video)) {
		part := video[start:end]
		start = end
		mainFlags, fileFlags, endFlags := uint16(0x11), uint16(0x8000), uint16(8)
		if i == 0 {
			mainFlags |= 0x100 // first volume
		} else {
			fileFlags |= 1 // split before
		}
		crc := crc32.ChecksumIEEE(video)
		if i < len(split) {
			fileFlags |= 2 // split after
			endFlags |= 1
			crc = crc32.ChecksumIEEE(part)
		}
		fields := le.AppendUint32(nil, uint32(len(part)))
		fields = le.AppendUint32(fields, uint32(len(video)))
		fields = append(fields, 2) // Windows
		fields = le.AppendUint32(fields, crc)
		fields = le.AppendUint32(fields, 0x50210000) // DOS timestamp
		fields = append(fields, 29, 0x30)            // unpack version, store
		fields = le.AppendUint16(fields, uint16(len(name)))
		fields = le.AppendUint32(fields, 0x20)
		v := append([]byte("Rar!\x1a\x07\x00"), block(0x73, mainFlags, make([]byte, 6))...)
		v = append(v, block(0x74, fileFlags, append(fields, name...))...)
		v = append(v, part...)
		v = append(v, block(0x7b, endFlags, le.AppendUint16(nil, uint16(i)))...)
		volumes = append(volumes, v)
	}
	return volumes
}

func fixtureVolumeNZB(volumes [][]byte) (*stubSource, []byte) {
	return fixtureVolumeNZBWithStride(volumes, 256)
}

func fixtureVolumeNZBWithStride(volumes [][]byte, stride int) (*stubSource, []byte) {
	s := &stubSource{articles: make(map[string]Article)}
	var xml strings.Builder
	xml.WriteString("<nzb>")
	for _, i := range []int{3, 1, 2} {
		v := volumes[i-1]
		if v == nil {
			continue
		}
		total := (len(v) + stride - 1) / stride
		fmt.Fprintf(&xml, `<file subject='"fixture.part%02d.rar" yEnc (1/%d)'><segments>`, i, total)
		for j := range total {
			id := fmt.Sprintf("%d-%d@test", i, j+1)
			s.articles[id] = Article{
				Data: v[j*stride : min((j+1)*stride, len(v))], Size: int64(len(v)),
				Begin: int64(j * stride), Part: j + 1, Total: total,
			}
			fmt.Fprintf(&xml, `<segment number="%d" bytes="310">%s</segment>`, j+1, id)
		}
		xml.WriteString("</segments></file>")
	}
	xml.WriteString("</nzb>")
	return s, []byte(xml.String())
}

func TestStoredArchiveRoundTrip(t *testing.T) {
	video, volumes := fixtureVolumes()
	s, nzb := fixtureVolumeNZB(volumes)
	dir := t.TempDir()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Add(t.Context(), nzb)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.calls) != 6 || !slices.Equal(s.calls[:2], []string{"1-1@test", "1-5@test"}) {
		t.Fatalf("first volume must complete before further probes: %v", s.calls)
	}
	slices.Sort(s.calls[2:])
	if strings.Join(s.calls[2:], ",") != "2-1@test,2-5@test,3-1@test,3-5@test" {
		t.Fatalf("expected only volume endpoints during admission, got %v", s.calls)
	}
	s.calls = nil
	l, err = Open(dir, s)
	if err != nil || len(s.calls) != 0 || l.Get(r.ID) == nil {
		t.Fatalf("cold restart: %v, fetches %v", err, s.calls)
	}
	for _, release := range []*Release{r, l.Get(r.ID)} {
		if len(release.Files) != 1 || release.Files[0].Name != "fixture.mkv" || release.Files[0].Size != int64(len(video)) {
			t.Fatalf("unexpected files: %+v", release.Files)
		}
	}
	f := l.Get(r.ID).Files[0]
	for _, tc := range []struct {
		off, length int
		articles    string
	}{
		{1536, 19, "2-3@test"},
		{0, 14, "1-1@test"},
		{len(video) - 10, 10, "3-5@test"},
		{1017, 16, "1-5@test,2-1@test"},
		{2046, 5, "2-5@test,3-1@test"},
	} {
		s.calls = nil
		buf := make([]byte, tc.length)
		n, err := l.ReadAt(t.Context(), f, buf, int64(tc.off))
		if err != nil || n != len(buf) || !bytes.Equal(buf, video[tc.off:tc.off+n]) || strings.Join(s.calls, ",") != tc.articles {
			t.Fatalf("at %d: read %x from %v, error %v", tc.off, buf[:n], s.calls, err)
		}
	}
	buf := make([]byte, len(video))
	if n, err := l.ReadAt(t.Context(), f, buf, 0); err != nil || n != len(video) || !bytes.Equal(buf, video) {
		t.Fatalf("full read: %d bytes, error %v", n, err)
	}
	delete(s.articles, "2-3@test")
	if n, err := l.ReadAt(t.Context(), f, buf[:10], 1536); n != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("missing interior article: %d bytes, error %v", n, err)
	}
}

func TestStoredArchiveFailsBeforePublish(t *testing.T) {
	for _, fault := range []string{"absent volume", "wrong volume number", "wrong unpacked size", "other member", "not media", "missing endpoint"} {
		t.Run(fault, func(t *testing.T) {
			_, v := fixtureVolumes()
			// Keep header checksums valid so the parser must check the fields.
			switch fault {
			case "absent volume":
				v[1] = nil
			case "wrong volume number":
				end := v[1][len(v[1])-9:]
				end[7] = 4
				binary.LittleEndian.PutUint16(end, uint16(crc32.ChecksumIEEE(end[2:])))
			case "not media":
				v[0][20+32+len("fixture.mkv")] = 0
			case "wrong unpacked size", "other member":
				for i, volume := range v {
					file := volume[20 : 20+32+len("fixture.mkv")]
					if fault == "wrong unpacked size" {
						file[11]++
					} else if i == 1 {
						file[32] = 'x'
					}
					binary.LittleEndian.PutUint16(file, uint16(crc32.ChecksumIEEE(file[2:])))
				}
			}
			s, nzb := fixtureVolumeNZB(v)
			if fault == "missing endpoint" {
				delete(s.articles, "2-1@test")
			}
			dir := t.TempDir()
			l, err := Open(dir, s)
			if err != nil {
				t.Fatal(err)
			}
			if r, err := l.Add(t.Context(), nzb); err == nil || r != nil || len(l.List()) != 0 {
				t.Fatalf("published invalid archive: %+v, %v", r, err)
			}
			if fault == "not media" && len(s.calls) != 2 {
				t.Fatalf("invalid first volume started further probes: %v", s.calls)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("partial manifest: %v, %v", files, err)
			}
		})
	}
}

type gatedVolumes struct {
	*stubSource
	started     chan string
	first, fail chan struct{}
	canceled    chan struct{}
}

func (s *gatedVolumes) Fetch(ctx context.Context, id string) (Article, error) {
	s.started <- id
	switch id {
	case "1-1@test":
		return s.stubSource.Fetch(ctx, id)
	case "1-5@test":
		select {
		case <-s.first:
			return s.stubSource.Fetch(ctx, id)
		case <-ctx.Done():
			return Article{}, ctx.Err()
		}
	case "2-1@test":
		select {
		case <-s.fail:
			return Article{}, io.ErrClosedPipe
		case <-ctx.Done():
			return Article{}, ctx.Err()
		}
	}
	<-ctx.Done()
	s.canceled <- struct{}{}
	return Article{}, ctx.Err()
}

func TestStoredArchiveProbeBoundAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, data := fixtureVolumes()
		src, nzb := fixtureVolumeNZB(data)
		volumes, err := parseNZB(nzb)
		if err != nil {
			t.Fatal(err)
		}
		// Two further volumes should stay queued until a worker is available.
		for i := 4; i <= 6; i++ {
			volumes = append(volumes, record{Name: fmt.Sprintf("fixture.part%02d.rar", i), IDs: []string{fmt.Sprintf("%d-1@test", i)}})
		}
		s := &gatedVolumes{
			stubSource: src,
			started:    make(chan string, 10),
			first:      make(chan struct{}),
			fail:       make(chan struct{}),
			canceled:   make(chan struct{}, 6),
		}
		l := &Library{source: s}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, _, err := l.probeArchive(ctx, volumes, nzbAdmission{}, nil)
			result <- err
		}()
		synctest.Wait()
		if len(s.started) != 2 || <-s.started != "1-1@test" || <-s.started != "1-5@test" {
			t.Fatal("other probes ran before first volume finished")
		}
		close(s.first)
		synctest.Wait()
		if len(s.started) != 3 {
			t.Fatalf("wanted 3 active probes, got %d", len(s.started))
		}
		close(s.fail)
		synctest.Wait()
		if len(result) != 1 || !errors.Is(<-result, io.ErrClosedPipe) || len(s.canceled) != 2 || len(s.started) != 3 {
			t.Fatal("failed probe should cancel its peers, return its error and leave pending work untouched")
		}
	})
}
