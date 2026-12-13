package mkvfilter

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func indirectSeek(id string, position, width int) []byte {
	var pos [4]byte
	binary.BigEndian.PutUint32(pos[:], uint32(position))
	return elementBytes("4dbb", elementBytes("53ab", hexBytes(id)), elementBytes("53ac", pos[len(pos)-width:]))
}

type indirectReader struct {
	prefix, suffix []byte
	suffixAt       int64
	tailErr        error
	reads          int
	bytesRead      int
	middleReads    int
}

var errIndirectMiddle = errors.New("unexpected read in Cluster range")

func (r *indirectReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	switch {
	case off+int64(len(p)) <= int64(len(r.prefix)):
		n, err := bytes.NewReader(r.prefix).ReadAt(p, off)
		r.bytesRead += n
		return n, err
	case off >= r.suffixAt:
		if r.tailErr != nil {
			return 0, r.tailErr
		}
		n, err := bytes.NewReader(r.suffix).ReadAt(p, off-r.suffixAt)
		r.bytesRead += n
		return n, err
	default:
		r.middleReads++
		return 0, errIndirectMiddle
	}
}

func TestPlanIndirectSeekHead(t *testing.T) {
	const (
		clusterCount = 80
		readWindow   = 4096
	)
	for _, tc := range []struct {
		name       string
		subtitle   bool
		extraWidth int
		tailErr    error
	}{
		{name: "subtitle", subtitle: true},
		{name: "audio and video only"},
		{name: "wider terminal index", subtitle: true, extraWidth: 1},
		{name: "tail unavailable", subtitle: true, tailErr: errUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audio := track(2, []byte{2}, "A_OPUS")
			video := track(1, []byte{1}, "V_MPEG4/ISO/AVC")
			entries := [][]byte{video, audio}
			wantEntries := [][]byte{video, audio}
			if tc.subtitle {
				entries = append(entries, track(3, []byte{17}, "S_TEXT/ASS"))
				wantEntries = append(wantEntries, track(3, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00"))
			}
			info := elementBytes("1549a966", elementBytes("2ad7b1", hexBytes("0f4240")))
			tracks := elementBytes("1654ae6b", entries...)
			chapters := elementBytes("1043a770", elementBytes("45b9"))
			cluster := elementBytes("1f43b675", elementBytes("e7", []byte{0}),
				elementBytes("a3", hexBytes("81000080a1")), elementBytes("a3", hexBytes("82000000a2")),
				elementBytes("ec", make([]byte, 1<<20)))
			leadingHead := func(position int) []byte {
				return elementBytes("114d9b74", indirectSeek("114d9b74", position, 4))
			}
			infoAt := len(leadingHead(0))
			tracksAt := infoAt + len(info)
			chaptersAt := tracksAt + len(tracks)
			clusterAt := chaptersAt + len(chapters)
			cuesAt := clusterAt + clusterCount*len(cluster)
			cues := elementBytes("1c53bb6b", elementBytes("bb", elementBytes("b3", []byte{0}),
				elementBytes("b7", elementBytes("f7", []byte{1}),
					elementBytes("f1", []byte{byte(clusterAt)}))))
			tagsAt := cuesAt + len(cues)
			tags := elementBytes("1254c367", elementBytes("7373", elementBytes("67c8",
				elementBytes("45a3", []byte("TITLE")), elementBytes("4487", []byte("Synthetic fixture")))))
			terminalHeadAt := tagsAt + len(tags)
			terminalHead := elementBytes("114d9b74",
				indirectSeek("1549a966", infoAt, 2+tc.extraWidth), indirectSeek("1654ae6b", tracksAt, 2),
				indirectSeek("1c53bb6b", cuesAt, 4), indirectSeek("1254c367", tagsAt, 4),
				indirectSeek("1043a770", chaptersAt, 1))
			if want := 83 + tc.extraWidth; len(terminalHead) != want {
				t.Fatalf("terminal SeekHead is %d bytes, want %d", len(terminalHead), want)
			}

			header := elementBytes("1a45dfa3", elementBytes("4282", []byte("matroska")))
			segmentSize := terminalHeadAt + len(terminalHead)
			header = append(header, binary.BigEndian.AppendUint32(hexBytes("18538067"), uint32(segmentSize)|1<<28)...)
			prefix := bytes.Join([][]byte{header, leadingHead(terminalHeadAt), info, tracks, chapters}, nil)
			suffix := bytes.Join([][]byte{cues, tags, terminalHead}, nil)
			reader := &indirectReader{
				prefix:   bytes.Join([][]byte{prefix, cluster[:readWindow]}, nil),
				suffix:   bytes.Join([][]byte{cluster[len(cluster)-readWindow:], suffix}, nil),
				suffixAt: int64(len(header) + cuesAt - readWindow),
				tailErr:  tc.tailErr,
			}
			extended := 0
			p, err := PlanWithOptions(reader, int64(len(header)+segmentSize),
				PlanOptions{OnExtendedScan: func() { extended++ }})
			if tc.tailErr != nil {
				if p != nil || !errors.Is(err, tc.tailErr) || errors.Is(err, ErrFormat) {
					t.Fatalf("Plan = %v, %v; want transient tail error %v", p, err, tc.tailErr)
				}
			} else if err != nil || (p != nil) != tc.subtitle {
				t.Fatalf("Plan = %v, %v; want projection = %t", p, err, tc.subtitle)
			}
			if reader.reads > 40 || reader.bytesRead > 4*readWindow || reader.middleReads != 0 || extended != 0 {
				t.Fatalf("Plan used %d reads (%d in the middle), %d bytes, and %d extended scans",
					reader.reads, reader.middleReads, reader.bytesRead, extended)
			}
			if tc.tailErr != nil {
				return
			}

			wantPrefix := bytes.Join([][]byte{header, leadingHead(terminalHeadAt), info,
				elementBytes("1654ae6b", wantEntries...), chapters}, nil)
			got := bytes.Clone(prefix)
			p.Apply(got, 0)
			if !bytes.Equal(got, wantPrefix) {
				t.Fatal("projected prefix differs from expected Tracks-only edits")
			}
			got = make([]byte, len(cluster))
			for i := range clusterCount {
				copy(got, cluster)
				p.Apply(got, int64(len(prefix)+i*len(cluster)))
				if !bytes.Equal(got, cluster) {
					t.Fatalf("projection changed Cluster %d", i)
				}
			}
			got = bytes.Clone(suffix)
			p.Apply(got, int64(len(header)+cuesAt))
			if !bytes.Equal(got, suffix) {
				t.Fatal("projection changed Cues, Tags, or terminal SeekHead")
			}
		})
	}
}

func TestPlanIndirectSeekHeadFallsBack(t *testing.T) {
	const (
		seekHeadID = "114d9b74"
		tracksID   = "1654ae6b"
		cuesID     = "1c53bb6b"
	)
	for _, name := range []string{
		"unknown Segment size",
		"missing trailing Tags entry",
		"missing early Chapters entry",
		"missing all trailing entries",
		"extra entry",
		"conflicting Tracks entries",
		"wrong Tracks position",
		"matching Tracks in Cluster payload",
		"matching Cues in Cluster payload",
		"distant Cues in later Cluster payload",
		"SeekHead in Cluster payload",
		"cyclic reference",
		"outside Segment",
		"oversized SeekHead",
		"nonterminal SeekHead",
	} {
		t.Run(name, func(t *testing.T) {
			leadingHead := func(position int) []byte {
				return indexEntries(testIndexEntry{id: seekHeadID, pos: position})
			}
			info := elementBytes("1549a966", elementBytes("2ad7b1", hexBytes("0f4240")))
			earlyTracks := elementBytes(tracksID, track(1, []byte{1}, "V_MPEG4/ISO/AVC"))
			lateTracks := elementBytes(tracksID, track(2, []byte{17}, "S_TEXT/ASS"))
			wantLateTracks := elementBytes(tracksID, track(2, []byte{33}, "M_F\x00\x00\x00\x00\x00\x00\x00"))
			chapters := elementBytes("1043a770", elementBytes("45b9"))
			cues := elementBytes(cuesID)
			tags := elementBytes("1254c367")
			infoAt := len(leadingHead(0))
			tracksAt := infoAt + len(info)
			chaptersAt := tracksAt + len(earlyTracks)
			clusterAt := chaptersAt + len(chapters)
			timestamp := elementBytes("e7", []byte{0})
			embeddedHead := indexEntries(testIndexEntry{id: tracksID, pos: tracksAt})
			embedded := bytes.Join([][]byte{lateTracks, cues, embeddedHead}, nil)
			cluster := elementBytes("1f43b675", timestamp, elementBytes("ec", embedded))
			embeddedAt := clusterAt + len(cluster) - len(embedded)
			var distantCuesAt int
			if name == "distant Cues in later Cluster payload" {
				padding := make([]byte, 2<<20)
				later := elementBytes("1f43b675", timestamp,
					elementBytes("ec", make([]byte, 64), cues, padding))
				distantCuesAt = clusterAt + len(cluster) + len(later) - len(padding) - len(cues)
				cluster = append(cluster, later...)
			}
			lateTracksAt := clusterAt + len(cluster)
			cuesAt := lateTracksAt + len(lateTracks)
			tagsAt := cuesAt + len(cues)
			headAt := tagsAt + len(tags)
			target := headAt
			entries := []testIndexEntry{
				{id: "1549a966", pos: infoAt},
				{id: tracksID, pos: tracksAt},
				{id: "1043a770", pos: chaptersAt},
				{id: cuesID, pos: cuesAt},
				{id: "1254c367", pos: tagsAt},
			}

			switch name {
			case "missing trailing Tags entry":
				entries = entries[:4]
			case "missing early Chapters entry":
				entries = append(entries[:2], entries[3:]...)
			case "missing all trailing entries":
				entries = entries[:3]
			case "extra entry":
				entries = append(entries, testIndexEntry{id: "1f43b675", pos: clusterAt})
			case "conflicting Tracks entries":
				entries = append(entries, testIndexEntry{id: tracksID, pos: lateTracksAt})
			case "wrong Tracks position":
				entries[1].pos = infoAt
			case "matching Tracks in Cluster payload":
				entries[1].pos = embeddedAt
			case "matching Cues in Cluster payload":
				entries[3].pos = embeddedAt + len(lateTracks)
			case "distant Cues in later Cluster payload":
				entries[3].pos = distantCuesAt
			case "SeekHead in Cluster payload":
				target = embeddedAt + len(lateTracks) + len(cues)
			case "cyclic reference":
				target = 0
			case "outside Segment":
				target = 1 << 30
			}
			head := indexEntries(entries...)
			if name == "oversized SeekHead" {
				size, width, err := vint(head[4:])
				if err != nil || int(size) != len(head)-4-width {
					t.Fatalf("invalid fixture SeekHead: %v", err)
				}
				head = elementBytes(seekHeadID, head[4+width:], elementBytes("ec", make([]byte, 4096)))
			}
			rest := [][]byte{cues, tags, head}
			if name == "nonterminal SeekHead" {
				rest = append(rest, elementBytes("ec", []byte{0}))
			}
			prefix := [][]byte{leadingHead(target), info, earlyTracks, chapters, cluster}
			render := func(tracks []byte) []byte {
				parts := append(append([][]byte{}, prefix...), tracks)
				parts = append(parts, rest...)
				if name == "unknown Segment size" {
					return unknownSizeDocument(parts...)
				}
				return document("matroska", parts...)
			}

			input := render(lateTracks)
			var reader io.ReaderAt = bytes.NewReader(input)
			if distantCuesAt != 0 {
				segmentPayload := len(input) - headAt - len(head)
				forbidden := int64(segmentPayload + distantCuesAt)
				reader = &metadataOnlyReader{
					Reader:       bytes.NewReader(input),
					forbiddenLo:  forbidden,
					forbiddenEnd: forbidden + int64(len(cues)),
				}
			}
			p, err := Plan(reader, int64(len(input)))
			if err != nil || p == nil {
				t.Fatalf("Plan = %v, %v; want fallback projection of late Tracks", p, err)
			}
			p.Apply(input, 0)
			if want := render(wantLateTracks); !bytes.Equal(input, want) {
				t.Fatal("fallback skipped late Tracks or edited bytes at an untrusted position")
			}
		})
	}
}
