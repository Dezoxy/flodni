package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log"
	"slices"
	"strings"
	"testing"
)

func directDurationFixture(duration string) []byte {
	// Two-byte size fields keep the synthetic Segment offsets fixed.
	elem := func(id string, parts ...[]byte) []byte {
		body := bytes.Join(parts, nil)
		return append(binary.BigEndian.AppendUint16([]byte(id), 0x4000|uint16(len(body))), body...)
	}
	track := func(n byte, codec string) []byte {
		return elem("\xae", elem("\xd7", []byte{n}), elem("\x73\xc5", []byte{n}), elem("\x83", []byte{n}), elem("\x86", []byte(codec)))
	}
	tag := func(n byte, value string) []byte {
		return elem("\x73\x73", elem("\x63\xc0", elem("\x63\xc5", []byte{n})),
			elem("\x67\xc8", elem("\x45\xa3", []byte("DURATION")), elem("\x44\x87", []byte(value))))
	}
	header := elem("\x1a\x45\xdf\xa3", elem("\x42\x82", []byte("matroska")))
	tracks := elem("\x16\x54\xae\x6b", track(1, "V_VP9"), track(2, "A_OPUS"))
	cluster := elem("\x1f\x43\xb6\x75", bytes.Repeat([]byte{0x5a}, 1024))
	tags := elem("\x12\x54\xc3\x67", tag(1, duration), tag(2, "00:43:09.250"))
	return append(header, elem("\x18\x53\x80\x67", tracks, cluster, tags)...)
}

func TestDurationWarningOnlyOnNewDirectAdmission(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	for _, tc := range []struct {
		duration string
		warn     bool
	}{
		{"00:00:26.001", true},
		{"00:43:09.001", false},
		{"not-a-length", false},
	} {
		logs.Reset()
		data := directDurationFixture(tc.duration)
		original := bytes.Clone(data)
		s, r := plainContinuationFixture(data, 512, ".mkv")
		nzb := []byte(`<nzb><file subject="video.mkv"><segments>
		<segment number="1">1@test</segment><segment number="2">2@test</segment>
		<segment number="3">3@test</segment></segments></file></nzb>`)
		lib, err := Open(t.TempDir(), s)
		if err != nil {
			t.Fatal(err)
		}
		s.check = func(context.Context, []string) error { return ErrUnsupported }
		if _, err := lib.Add(t.Context(), nzb); !errors.Is(err, ErrUnsupported) || logs.Len() != 0 {
			t.Fatalf("failed admission: %v, %q", err, logs.String())
		}
		s.check = nil
		r.Size, r.Stride = int64(len(data)), 512
		id, _, err := lib.encodeManifest([]record{r}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			s.calls, s.checks = nil, nil
			rel, err := lib.Add(t.Context(), nzb)
			if err != nil || len(rel.Files) != 1 || rel.Files[0].Size != int64(len(data)) || rel.ID != id {
				t.Fatalf("admission: %v, %v", rel, err)
			}
			if !slices.Equal(s.calls, []string{"1@test", "3@test"}) || len(s.checks) != 1 || !slices.Equal(s.checks[0], r.IDs) {
				t.Fatalf("unexpected provider work: %v, %v", s.calls, s.checks)
			}
		}
		const message = "[Usenet] MKV metadata declares an unusually short primary video relative to audio or container duration"
		if tc.warn && (!strings.HasSuffix(logs.String(), message+"\n") || bytes.Count(logs.Bytes(), []byte("\n")) != 1) || !tc.warn && logs.Len() != 0 {
			t.Fatalf("duration %q, log %q", tc.duration, logs.String())
		}
		if strings.Contains(logs.String(), "video.mkv") || strings.Contains(logs.String(), "@test") || strings.Contains(logs.String(), tc.duration) {
			t.Fatal("logged source metadata")
		}
		out := make([]byte, len(data))
		n, err := lib.ReadAt(t.Context(), lib.Get(id).Files[0], out, 0)
		if err != nil || n != len(out) || !bytes.Equal(out, original) {
			t.Fatalf("changed media bytes: %d, %v", n, err)
		}
	}
}
