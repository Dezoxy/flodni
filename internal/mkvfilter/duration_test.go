package mkvfilter

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"testing"
)

func durationTag(uid byte, name, value string) []byte {
	return elementBytes("7373", elementBytes("63c0", elementBytes("63c5", []byte{uid, 5})),
		elementBytes("67c8", elementBytes("45a3", []byte(name)), elementBytes("4487", []byte(value))))
}

func TestShortMatroskaVideo(t *testing.T) {
	video := track(1, []byte{1}, "V_MPEGH/ISO/HEVC")
	audio := track(2, []byte{2}, "A_OPUS")
	short := durationTag(1, "DURATION", "00:00:37.012345600")
	long := durationTag(2, "DURATION", "00:47:23.123000000")
	tags := elementBytes("1254c367", short, long)
	cluster := elementBytes("1f43b675", elementBytes("a3", []byte("media")))
	duration := func(n float64) []byte {
		return elementBytes("4489", binary.BigEndian.AppendUint64(nil, math.Float64bits(n)))
	}
	for _, tc := range []struct {
		name              string
		video, tags, info []byte
		want              bool
	}{
		{"audio", video, tags, nil, true},
		{"boundary", video, elementBytes("1254c367", durationTag(1, "DURATION", "00:01:00.000000000"), durationTag(2, "DURATION", "00:10:00.000000000")), nil, true},
		{"container", video, elementBytes("1254c367", short), duration(600000), true},
		{"scaled container", video, elementBytes("1254c367", short), bytes.Join([][]byte{
			elementBytes("2ad7b1", binary.BigEndian.AppendUint32(nil, 1000000000)),
			elementBytes("4489", binary.BigEndian.AppendUint32(nil, math.Float32bits(600))),
		}, nil), true},
		{"short container", video, elementBytes("1254c367", short), duration(599999), false},
		{"invalid container", video, elementBytes("1254c367", short), duration(math.Inf(1)), false},
		{"conflicting container", video, tags, duration(10000), false},
		{"duplicate scale", video, tags, bytes.Repeat(elementBytes("2ad7b1", []byte{1}), 2), false},
		{"missing duration", video, elementBytes("1254c367", long), duration(600000), false},
		{"missing audio duration", video, elementBytes("1254c367", short), nil, false},
		{"unknown target", video, elementBytes("1254c367", short, durationTag(3, "DURATION", "00:11:20")), nil, false},
		{"duplicate uid", track(2, []byte{1}, "V_VP9"), tags, nil, false},
		{"duplicate videos", append(bytes.Clone(video), track(3, []byte{1}, "V_AV1")...), tags, nil, false},
		{"disabled", track(1, []byte{1}, "V_VP9", elementBytes("b9", []byte{0})), tags, nil, false},
		{"image", track(1, []byte{1}, "V_MJPEG"), tags, nil, false},
		{"cover", track(1, []byte{1}, "V_VP9", elementBytes("536e", []byte("Cover art"))), tags, nil, false},
		{"still", video, elementBytes("1254c367", short, long, durationTag(1, "NUMBER_OF_FRAMES", "1")), nil, false},
		{"duplicate timing", video, elementBytes("1254c367", short, long, durationTag(1, "DURATION", "00:47:23")), nil, false},
		{"short audio", video, elementBytes("1254c367", short, durationTag(2, "DURATION", "00:09:59.999999999")), nil, false},
		{"attachment", video, elementBytes("1941a469", tags), duration(600000), false},
		{"media", video, elementBytes("1f43b675", tags), duration(600000), false},
		{"truncated tag", video, tags[:len(tags)-1], nil, false},
		{"element budget", video, tags, bytes.Repeat(elementBytes("ec"), maxMetadataElements), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := document("matroska", elementBytes("1549a966", tc.info), elementBytes("1654ae6b", tc.video, audio), tc.tags, cluster)
			if got := ShortMatroskaVideo(bytes.NewReader(data), int64(len(data))); got != tc.want {
				t.Fatalf("warning = %v, want %v", got, tc.want)
			}
		})
	}
	for _, value := range []string{"00:00:00", "00:01:00.000000001", "00:00:60", "00:00:0", "00:00:12.1234567890", "-1", "unknown"} {
		data := document("matroska", elementBytes("1654ae6b", video, audio), elementBytes("1254c367", durationTag(1, "DURATION", value), long), cluster)
		if ShortMatroskaVideo(bytes.NewReader(data), int64(len(data))) {
			t.Errorf("unexpected warning for %q", value)
		}
	}
}

type durationEnds struct {
	data       []byte
	head, tail int64
}

func (r durationEnds) ReadAt(buf []byte, off int64) (int, error) {
	if off < r.tail && off+int64(len(buf)) > r.head {
		return 0, io.EOF
	}
	return bytes.NewReader(r.data).ReadAt(buf, off)
}

func TestShortMatroskaVideoIndexedTail(t *testing.T) {
	tracks := elementBytes("1654ae6b", track(1, []byte{1}, "V_MPEG4/ISO/AVC"), track(2, []byte{2}, "A_AAC"))
	tags := elementBytes("1254c367", durationTag(1, "DURATION", "00:00:08.001"), durationTag(2, "DURATION", "00:25:00.001"))
	cluster := elementBytes("1f43b675", bytes.Repeat([]byte{1}, 4096))
	seek := func(n int) []byte {
		return elementBytes("114d9b74", elementBytes("4dbb", elementBytes("53ab", hexBytes("1254c367")), elementBytes("53ac", binary.BigEndian.AppendUint32(nil, uint32(n)))))
	}
	offset := len(seek(0)) + len(tracks) + 2*len(cluster)
	media := bytes.Repeat(cluster, 2)
	embedded := elementBytes("1f43b675", make([]byte, len(media)-6), tags)
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"indexed", document("matroska", seek(offset), tracks, media, tags), true},
		{"no index", document("matroska", tracks, media, tags), false},
		{"wrong offset", document("matroska", seek(offset+1), tracks, media, tags), false},
		{"inside first cluster", document("matroska", seek(offset), tracks, embedded), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.data
			size := int64(len(data))
			ends := durationEnds{data, 512, size - int64(len(tags))}
			if got := ShortMatroskaVideo(ends, size); got != tc.want {
				t.Fatalf("warning = %v, want %v", got, tc.want)
			}
			ends.tail++
			if ShortMatroskaVideo(ends, size) {
				t.Fatal("warned on incomplete tail")
			}
		})
	}
}
