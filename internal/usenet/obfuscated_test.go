package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const opaqueToken = "Ab12Xy89"
const indexFile = `<file subject="video.par2"><segments><segment number="1" bytes="500">index@test</segment></segments></file>`

func opaqueFixture(name string, video []byte, stride int) (*stubSource, string) {
	source, r := plainContinuationFixture(video, stride, "")
	index := par2TestIndex(name, video)
	source.articles["index@test"] = Article{Data: index, Size: int64(len(index)), Part: 1}
	var nzb strings.Builder
	nzb.WriteString(`<nzb><file subject='"` + opaqueToken + `" yEnc'><segments>`)
	for i, id := range r.IDs {
		fmt.Fprintf(&nzb, `<segment number="%d">%s</segment>`, i+1, id)
	}
	nzb.WriteString("</segments></file>" + indexFile + "</nzb>")
	return source, nzb.String()
}

func opaqueVideo() []byte {
	source, _ := directTaggedFixture(".mkv")
	data := bytes.Repeat([]byte{9}, 2*par2PrefixBytes+13)
	copy(data, source.articles["head@test"].Data)
	copy(data[par2PrefixBytes:], "middle")
	copy(data[2*par2PrefixBytes:], "end")
	return data
}

func TestIdentifyObfuscated(t *testing.T) {
	video := opaqueVideo()
	s, nzb := opaqueFixture("video.mkv", video, par2PrefixBytes)
	dir := t.TempDir()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.Add(t.Context(), []byte(nzb))
	checkDetail(t, err, reasonNZBNoVideo, string(detailOpaque))
	if len(s.calls)+len(s.checks) != 0 {
		t.Fatal("disabled path reached provider")
	}
	l.EnableObfuscatedIdentification()
	r, err := l.Add(t.Context(), []byte(nzb))
	if err != nil || len(r.Files) != 1 || r.Files[0].Name != "video.mkv" || r.Files[0].Size != int64(len(video)) {
		t.Fatalf("identified release: %v", err)
	}
	if strings.Join(s.calls, ",") != "index@test,1@test,3@test" || len(s.checks) != 1 ||
		strings.Join(s.checks[0], ",") != "1@test,2@test,3@test" {
		t.Fatalf("unexpected reads %v or availability checks %v", s.calls, s.checks)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, r.ID+".json"))
	if err != nil || bytes.Contains(manifest, []byte(opaqueToken)) || bytes.Contains(manifest, []byte("index@test")) {
		t.Fatal("missing manifest or retained identification metadata")
	}
	s.calls, s.checks = nil, nil
	delete(s.articles, "index@test")
	ordinary := strings.Replace(nzb, opaqueToken, "video.mkv", 1)
	again, err := l.Add(t.Context(), []byte(ordinary))
	if err != nil || again.ID != r.ID || strings.Join(s.calls, ",") != "1@test,3@test" {
		t.Fatalf("ordinary release changed: %v", err)
	}
	s.calls, s.checks = nil, nil
	reopen, err := Open(dir, s)
	if err != nil || reopen.Get(r.ID) == nil || len(s.calls)+len(s.checks) != 0 {
		t.Fatalf("reopen: %v", err)
	}
	for _, off := range []int{2*par2PrefixBytes - 3, par2PrefixBytes - 3, 0} {
		got := make([]byte, 10)
		n, err := reopen.ReadAt(t.Context(), reopen.Get(r.ID).Files[0], got, int64(off))
		if err != nil || n != len(got) || !bytes.Equal(got, video[off:off+n]) {
			t.Fatalf("offset %d: read %d bytes, %v", off, n, err)
		}
	}
}

func TestIdentifyObfuscatedSingleArticleMP4(t *testing.T) {
	video := append(directMP4Metadata("avc1", true), []byte("data")...)
	s, nzb := opaqueFixture("video.MP4", video, len(video))
	nzb = strings.Replace(strings.Replace(nzb, indexFile, "", 1), "<nzb>", "<nzb>"+indexFile, 1)
	nzb = strings.ReplaceAll(nzb, " yEnc", " yEnc (1/1)")
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	l.EnableObfuscatedIdentification()
	r, err := l.Add(t.Context(), []byte(nzb))
	if err != nil || r.Files[0].Name != "video.MP4" || strings.Join(s.calls, ",") != "index@test,1@test" {
		t.Fatalf("single article import: %v, calls %v", err, s.calls)
	}
}

func TestIdentifyObfuscatedRejectBeforeFetch(t *testing.T) {
	s, nzb := opaqueFixture("video.mkv", opaqueVideo(), par2PrefixBytes)
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	l.EnableObfuscatedIdentification()
	change := func(from, to string) string { return strings.Replace(nzb, from, to, 1) }
	for _, bad := range []string{
		passwordTagged(nzb), nzb + "<malformed", taggedExtraFile(nzb, "another"), taggedExtraFile(nzb, "more.par2"),
		taggedExtraFile(nzb, "extra.nfo"), taggedExtraFile(nzb, "sample.mkv"), taggedExtraFile(nzb, "unknown.bin"),
		change(`"Ab12Xy89" yEnc`, "Ab12Xy89 yEnc second.mkv"),
		change(`"Ab12Xy89" yEnc`, `second.mp4 "Ab12Xy89" yEnc`),
		change(`"Ab12Xy89" yEnc`, `"Ab12Xy89" yEnc (1/2)`),
		change("video.par2", "video.par2 yEnc second.mkv"),
		change("video.par2", "extra.mkv video.par2"),
		change("video.par2", "other.mp4 &quot;video.par2&quot; yEnc"),
		change(indexFile, ""), change("video.par2", "file.vol00+01.par2"), change("video.par2", "file.VOL01-02.PAR2"),
		change("video.par2", "Key.par2"), change("video.par2", "teſt.par2"),
		change("video.par2", "file.vol001.par2"), change("video.par2", "../file.par2"),
		change(opaqueToken, "sample"), change(opaqueToken, "x.bin"), change(opaqueToken, "x.rar"),
		change(opaqueToken, "../opaque"), change(opaqueToken, "two words"), change("index@test", "1@test"),
		change(`bytes="500"`, `bytes="1048577"`), change(`number="2"`, `number="4"`),
		change("index@test</segment>", `index@test</segment><segment number="2">part@test</segment>`),
	} {
		if r, err := l.Add(t.Context(), []byte(bad)); err == nil || r != nil || len(s.calls)+len(s.checks) != 0 {
			t.Fatalf("ineligible declaration reached provider or catalog: %v", err)
		}
	}
}

func TestIdentifyObfuscatedRejectEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, calls string
		want        error
	}{
		{"malformed index", "index@test", ErrUnsupported},
		{"oversized index", "index@test", ErrUnsupported},
		{"partial index", "index@test", ErrUnsupported},
		{"wrong index part", "index@test", ErrUnsupported},
		{"index transport", "index@test", io.ErrUnexpectedEOF},
		{"video transport", "index@test,1@test", io.ErrUnexpectedEOF},
		{"wrong size", "index@test,1@test", ErrUnsupported},
		{"wrong prefix", "index@test,1@test", ErrUnsupported},
		{"short prefix", "index@test,1@test", ErrUnsupported},
		{"wrong first offset", "index@test,1@test", ErrUnsupported},
		{"wrong tail offset", "index@test,1@test,3@test", ErrUnsupported},
		{"invalid tracks", "index@test,1@test,3@test", ErrUnsupported},
		{"missing middle", "index@test,1@test,3@test", ErrUnsupported},
		{"quota", "index@test,1@test,3@test", ErrCatalogFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video, stride := opaqueVideo(), par2PrefixBytes
			if tc.name == "short prefix" {
				stride--
			}
			if tc.name == "invalid tracks" {
				video[8] ^= 1
			}
			s, nzb := opaqueFixture("video.mkv", video, stride)
			index, head, tail := s.articles["index@test"], s.articles["1@test"], s.articles["3@test"]
			switch tc.name {
			case "malformed index":
				index.Data[0] ^= 1
			case "oversized index":
				index.Data = make([]byte, maxPAR2IndexBytes+1)
				index.Size = int64(len(index.Data))
			case "partial index":
				index.Size++
			case "wrong index part":
				index.Total = 2
			case "wrong size":
				head.Size++
			case "wrong prefix":
				head.Data[100] ^= 1
			case "wrong first offset":
				head.Begin++
			case "wrong tail offset":
				tail.Begin++
			case "missing middle":
				s.check = func(_ context.Context, ids []string) error {
					if slices.Contains(ids, "2@test") {
						return reject(reasonArticleMissing, ErrUnsupported)
					}
					return nil
				}
			}
			s.articles["index@test"], s.articles["1@test"], s.articles["3@test"] = index, head, tail
			if tc.name == "index transport" {
				delete(s.articles, "index@test")
			}
			if tc.name == "video transport" {
				delete(s.articles, "1@test")
			}
			dir := t.TempDir()
			l, err := Open(dir, s)
			if err != nil {
				t.Fatal(err)
			}
			l.EnableObfuscatedIdentification()
			if tc.name == "quota" {
				l.limit = 1
			}
			r, err := l.Add(t.Context(), []byte(nzb))
			if r != nil || !errors.Is(err, tc.want) || strings.Join(s.calls, ",") != tc.calls || len(l.List()) != 0 {
				t.Fatalf("unexpected result: %v, calls %v", err, s.calls)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatal("failed admission wrote manifest")
			}
		})
	}
}

func TestIdentifyObfuscatedTwoArticleChecksum(t *testing.T) {
	video := opaqueVideo()[:par2PrefixBytes+13]
	s, nzb := opaqueFixture("video.mkv", video, par2PrefixBytes)
	dir := t.TempDir()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	l.EnableObfuscatedIdentification()
	tail := s.articles["2@test"].Data
	tail[0] ^= 1
	r, err := l.Add(t.Context(), []byte(nzb))
	checkDetail(t, err, reasonNZBNoVideo, string(detailOpaque))
	if r != nil || len(l.List()) != 0 || len(s.checks) != 0 || strings.Join(s.calls, ",") != "index@test,1@test,2@test" {
		t.Fatal("mismatched tail was accepted or caused extra provider calls")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("mismatched tail left a manifest")
	}
	tail[0] ^= 1
	s.calls = nil
	if _, err := l.Add(t.Context(), []byte(nzb)); err != nil || strings.Join(s.calls, ",") != "index@test,1@test,2@test" {
		t.Fatalf("verified two-article file: %v, calls %v", err, s.calls)
	}
}
