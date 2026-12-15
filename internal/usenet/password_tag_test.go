package usenet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/javi11/nntppool/v5"
)

const ignoredPassword = "synthetic-value-never-retained"

func passwordTagged(nzb string) string {
	return strings.Replace(nzb, "<nzb>", `<nzb><head><meta type="password">`+ignoredPassword+`</meta></head>`, 1)
}

func directTaggedFixture(extension string) (*stubSource, string) {
	// A definite Tracks element before an open-ended Segment's first Cluster.
	first := []byte("\x1a\x45\xdf\xa3\x8b\x42\x82\x88matroska" +
		"\x18\x53\x80\x67\xff\x16\x54\xae\x6b\x8e\xae\x8c\x83\x81\x01\x86\x87V_CODEC" +
		"\x1f\x43\xb6\x75\x84")
	if extension == ".mp4" {
		first = directMP4Metadata("avc1", true)
	}
	last := []byte("tail")
	size := int64(len(first) + len(last))
	return &stubSource{articles: map[string]Article{
		"head@test": {Data: first, Size: size, Part: 1, Total: 2},
		"tail@test": {Data: last, Size: size, Part: 2, Total: 2, Begin: int64(len(first))},
	}}, `<nzb><file subject="video` + extension + `"><segments>
<segment number="1">head@test</segment><segment number="2">tail@test</segment>
</segments></file></nzb>`
}

func directMP4Metadata(codec string, populated bool) []byte {
	box := func(kind string, contents ...[]byte) []byte {
		payload := bytes.Join(contents, nil)
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(payload)+8)), kind...), payload...)
	}
	one := []byte{0, 0, 0, 0, 0, 0, 0, 1}
	header := func(length int) []byte {
		buf := make([]byte, length)
		buf[15] = 1
		return buf
	}
	handler := make([]byte, 24)
	copy(handler[8:], "vide")
	sample := box(codec, one, make([]byte, 70))
	reference := box("dinf", box("dref", one, box("url ", []byte{0, 0, 0, 1})))
	count := make([]byte, 8)
	var timing, chunks, offsets []byte
	sizes := make([]byte, 12)
	if populated {
		count = one
		timing = []byte{0, 0, 0, 1, 0, 0, 0, 1}
		chunks = []byte{0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}
		offsets = make([]byte, 4)
		sizes[7], sizes[11] = 4, 1
	}
	table := box("stbl", box("stsd", one, sample), box("stts", count, timing),
		box("stsc", count, chunks), box("stco", count, offsets), box("stsz", sizes))
	media := box("mdia", box("mdhd", header(24)), box("hdlr", handler), box("minf", reference, table))
	movie := box("moov", box("mvhd", header(100)), box("trak", box("tkhd", header(84)), media))
	return bytes.Join([][]byte{box("ftyp", []byte("isom\x00\x00\x00\x00")), movie, []byte("\x00\x00\x00\x0cmdat")}, nil)
}

func taggedExtraFile(nzb, name string) string {
	return addTaggedSidecar(nzb, name, "sidecar@test")
}

func addTaggedSidecar(nzb, name, id string) string {
	return strings.Replace(nzb, "</nzb>", `<file subject="`+name+`"><segments><segment number="1">`+id+`</segment></segments></file></nzb>`, 1)
}

func TestPasswordTaggedDirectVideoUsesSameManifest(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			source, nzb := directTaggedFixture(extension)
			dir := t.TempDir()
			lib, err := Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			tagged := passwordTagged(taggedExtraFile(nzb, "video.vol00+01.par2"))
			tagged = addTaggedSidecar(tagged, "video.SFV", "sfv@test")
			tagged = addTaggedSidecar(tagged, "video.NfO", "nfo@test")
			release, err := lib.Add(t.Context(), []byte(tagged))
			if err != nil || len(release.Files) != 1 {
				t.Fatalf("direct admission: %v", err)
			}
			if got := strings.Join(source.calls, ","); got != "head@test,tail@test" {
				t.Fatalf("expected both video boundaries only, got %q", got)
			}
			if len(source.checks) != 1 || strings.Join(source.checks[0], ",") != "head@test,tail@test" {
				t.Fatalf("expected only video STAT, got %v", source.checks)
			}
			again, err := lib.Add(t.Context(), []byte(strings.Replace(tagged, ignoredPassword, "another-synthetic-value", 1)))
			if err != nil || again.ID != release.ID {
				t.Fatalf("tag affected retry: %v", err)
			}
			plain, err := lib.Add(t.Context(), []byte(nzb))
			if err != nil || plain.ID != release.ID {
				t.Fatalf("tag affected identity: %v", err)
			}
			manifest, err := os.ReadFile(filepath.Join(dir, release.ID+".json"))
			if err != nil || bytes.Contains(manifest, []byte(ignoredPassword)) || bytes.Contains(manifest, []byte("sidecar@test")) ||
				bytes.Contains(manifest, []byte("sfv@test")) || bytes.Contains(manifest, []byte("nfo@test")) {
				t.Fatal("admission retained irrelevant metadata", err)
			}
			reload, err := Open(dir, source)
			if err != nil || reload.Get(release.ID) == nil {
				t.Fatalf("reload: %v", err)
			}
		})
	}
}

func TestPasswordTaggedDirectAmbiguityRejectedBeforeFetch(t *testing.T) {
	source, nzb := directTaggedFixture(".mkv")
	lib, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"second.mp4", "sample.mkv", "video.zip", "unknown.bin", "../video.par2", "../video.sfv", "../video.nfo"} {
		t.Run(extra, func(t *testing.T) {
			if r, err := lib.Add(t.Context(), []byte(passwordTagged(taggedExtraFile(nzb, extra)))); r != nil || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("ambiguous tagged upload accepted: %v", err)
			}
		})
	}
	for _, ext := range []string{".sfv", ".nfo"} {
		repeated := addTaggedSidecar(taggedExtraFile(nzb, "video"+ext), "another"+strings.ToUpper(ext), "duplicate@test")
		if r, err := lib.Add(t.Context(), []byte(passwordTagged(repeated))); r != nil || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("repeated tagged sidecar accepted: %v", err)
		}
	}
	if len(source.calls) != 0 || len(source.checks) != 0 || len(lib.List()) != 0 {
		t.Fatal("ambiguous upload reached the provider")
	}
}

func TestPasswordTaggedFailedBoundaryNeverPublishes(t *testing.T) {
	for _, name := range []string{"wrong signature", "wrong tail", "missing tail"} {
		t.Run(name, func(t *testing.T) {
			source, nzb := directTaggedFixture(".mkv")
			switch name {
			case "wrong signature":
				source.articles["head@test"].Data[0] = 0xff
			case "wrong tail":
				tail := source.articles["tail@test"]
				tail.Begin--
				source.articles["tail@test"] = tail
			case "missing tail":
				delete(source.articles, "tail@test")
			}
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			if r, err := lib.Add(t.Context(), []byte(passwordTagged(nzb))); r != nil || err == nil || strings.Contains(err.Error(), ignoredPassword) {
				t.Fatalf("failed boundary did not reject safely: %v", err)
			}
			if len(source.calls) == 0 || len(source.checks) != 0 || len(lib.List()) != 0 {
				t.Fatal("failed proof did not stop admission before STAT")
			}
		})
	}
}

func TestPasswordTaggedUnverifiedContainerMetadataNeverPublishes(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			source, nzb := directTaggedFixture(extension)
			head := source.articles["head@test"]
			if extension == ".mkv" {
				at := bytes.Index(head.Data, []byte("\x83\x81\x01")) + 3
				head.Data = bytes.Replace(head.Data, head.Data[at:at+9], []byte("\x6d\x80\x86\x62\x40\x83\x50\x35\x80"), 1)
			} else {
				head.Data = bytes.Replace(head.Data, []byte("avc1"), []byte("encv"), 1)
			}
			source.articles["head@test"] = head
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := lib.Add(t.Context(), []byte(passwordTagged(nzb))); got != nil || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("protected track metadata accepted: %v", err)
			}
			if len(source.calls) != 2 || len(source.checks) != 0 || len(lib.List()) != 0 {
				t.Fatal("expected endpoint reads and no STAT or publication")
			}
		})
	}
}

func TestPasswordTaggedMP4NeedsClearEntryAndSamples(t *testing.T) {
	for _, tc := range []struct {
		name, codec string
		populated   bool
	}{{"unknown codec", "xxxx", true}, {"empty tables", "avc1", false}} {
		t.Run(tc.name, func(t *testing.T) {
			source, nzb := directTaggedFixture(".mp4")
			head, tail := source.articles["head@test"], source.articles["tail@test"]
			head.Data = directMP4Metadata(tc.codec, tc.populated)
			head.Size = int64(len(head.Data) + len(tail.Data))
			tail.Size, tail.Begin = head.Size, int64(len(head.Data))
			source.articles["head@test"], source.articles["tail@test"] = head, tail
			lib, err := Open(t.TempDir(), source)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Add(t.Context(), []byte(passwordTagged(nzb))); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("unproven tagged MP4: %v", err)
			}
			if len(source.calls) != 2 || len(source.checks) != 0 || len(lib.List()) != 0 {
				t.Fatal("expected endpoint reads and no STAT or publication")
			}
			if _, err := lib.Add(t.Context(), []byte(nzb)); err != nil {
				t.Fatalf("the existing untagged MP4 path rejected the fixture: %v", err)
			}
		})
	}
}

func TestPasswordTaggedChecksTailCRCThroughNNTP(t *testing.T) {
	addr, roots, requests := articleServer(t)
	provider, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	lib, err := Open(t.TempDir(), provider)
	if err != nil {
		t.Fatal(err)
	}
	nzb := passwordTagged(`<nzb><file subject="video.mkv"><segments>
<segment number="1">head@test</segment><segment number="2">invalid@test</segment>
</segments></file></nzb>`)
	if r, err := lib.Add(t.Context(), []byte(nzb)); r != nil || err == nil || !strings.Contains(err.Error(), "probe last article") {
		t.Fatalf("unverified yEnc tail: %v", err)
	}
	if requests.Load() != 2 || len(lib.List()) != 0 {
		t.Fatal("tail CRC failure did not prevent publication")
	}
}

func TestConfirmedMissingArticleRequiresDefinitiveResponse(t *testing.T) {
	if !confirmedMissingArticle(nntppool.ErrArticleNotFound) ||
		confirmedMissingArticle(nntppool.ErrArticleUnconfirmed) ||
		confirmedMissingArticle(errors.Join(nntppool.ErrArticleNotFound, nntppool.ErrArticleUnconfirmed)) {
		t.Fatal("ambiguous response was treated as a definitive miss")
	}
}
