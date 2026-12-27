package daemon

import (
	"bytes"
	"crypto/sha1"
	"strconv"
	"strings"
	"testing"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// Read deltas because the counters, like the engine, outlive a daemon App.
type pieceCounts struct {
	failures, repeats, afterCompletion, completions, spans, unmapped int64
}

func readPieceCounts(t *testing.T, base pieceCounts) pieceCounts {
	t.Helper()
	body := scrape(t).Body.String()
	value := func(name string) int64 {
		t.Helper()
		_, rest, found := strings.Cut(body, "\n"+name+" ")
		if !found || !strings.Contains(body, "# TYPE "+name+" counter\n") || strings.Contains(body, "\n"+name+"{") {
			t.Fatalf("missing or labelled counter %s", name)
		}
		raw, _, _ := strings.Cut(rest, "\n")
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("%s = %q: %v", name, raw, err)
		}
		return v
	}
	return pieceCounts{
		value("flodni_piece_failures_total") - base.failures,
		value("flodni_piece_repeat_failures_total") - base.repeats,
		value("flodni_piece_failures_after_completion_total") - base.afterCompletion,
		value("flodni_piece_completions_after_failure_total") - base.completions,
		value("flodni_piece_failure_spans_total") - base.spans,
		value("flodni_piece_failures_unmapped_total") - base.unmapped,
	}
}

// Use a real piece verifier with no peers. Only the torrent lookup and the
// delayed cleanup timer are replaced. The short final piece covers the last
// bytes of the video and the entire sidecar.
func TestPieceDropRepeatedBoundaryFailures(t *testing.T) {
	useEngineReadPath(t)
	old := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = old })
	const pieceSize, tail, side = 16 << 10, 8192, 128
	good := wantPattern(tail+side, pieceSize)
	first, last := sha1.Sum(wantPattern(pieceSize, 0)), sha1.Sum(good)
	private := true
	info, err := bencode.Marshal(metainfo.Info{
		Name: "fixture", PieceLength: pieceSize, Pieces: append(first[:], last[:]...), Private: &private,
		Files: []metainfo.FileInfo{
			{Path: []string{"a.mkv"}, Length: pieceSize + tail},
			{Path: []string{"b.srt"}, Length: side},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := torrstor.NewStorage(4 * pieceSize)
	t.Cleanup(func() { _ = storage.Close() })
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = storage
	cfg.DisableTCP, cfg.DisableUTP, cfg.NoDefaultPortForwarding = true, true, true
	cfg.NoDHT, cfg.DisablePEX, cfg.DisableTrackers = true, true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	tr := &torr.Torrent{Torrent: live}
	hash := live.InfoHash().HexString()
	stubSpans(t, func(h string, off, n int64) []torr.FileSpan {
		if h != hash || off != pieceSize || n != tail+side {
			t.Errorf("unexpected failed range at %d length %d", off, n)
		}
		return tr.FileSpans(off, n)
	})
	timers := stubDropTimer(t)
	installPieceDropHook()
	t.Cleanup(func() { torrstor.SetPieceFailHook(nil) })
	const video, subtitle = "/test/a.mkv", "/test/b.srt"
	watchPath(t, video, hash, 1, pieceSize+tail)
	watchPath(t, subtitle, hash, 2, side)
	cache := func() {
		raCache.Put(video, pieceSize, pieceSize+tail-1, good[:tail])
		raCache.Put(subtitle, 0, side-1, good[tail:])
		if !raCache.Exists(video, pieceSize) || !raCache.Exists(subtitle, 0) {
			t.Fatal("expected both spans to be cached before cleanup")
		}
	}
	checkDropped := func() {
		t.Helper()
		if raCache.Exists(video, pieceSize) || raCache.Exists(subtitle, 0) {
			t.Fatal("one of the two failed spans survived cleanup")
		}
	}

	p := live.Piece(1)
	write := func(data []byte) {
		t.Helper()
		if n, err := p.Storage().WriteAt(data, 0); n != len(data) || err != nil {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	verify := func(complete bool) {
		t.Helper()
		p.VerifyData()
		waitUntil(t, "piece verification", func() bool {
			s := p.State()
			return !s.Marking && !s.Checking && s.Complete == complete
		})
	}
	base := readPieceCounts(t, pieceCounts{})
	start := dashboardEvidence(t, "integrity")
	check := func(want pieceCounts) {
		t.Helper()
		if got := readPieceCounts(t, base); got != want {
			t.Fatalf("piece counters = %+v, want %+v", got, want)
		}
		sample := dashboardEvidence(t, "integrity")
		for name, delta := range map[string]int64{
			"failures": want.failures, "repeats": want.repeats,
			"failures_after_completion": want.afterCompletion, "completions_after_failure": want.completions,
			"file_spans": want.spans, "unmapped": want.unmapped,
			"ram_chunks_dropped": 2 * want.spans, // one per span on each pass
		} {
			if got := sample[name] - start[name]; got != delta {
				t.Fatalf("%s increased by %d, want %d", name, got, delta)
			}
		}
	}
	bad := bytes.Clone(good)
	bad[tail] ^= 1
	fail := func() {
		t.Helper()
		cache()
		write(bad)
		verify(false)
		waitUntil(t, "one delayed cleanup", func() bool { return len(timers.scheduled()) == 1 })
		checkDropped()
		cache()
		timers.fire()
		checkDropped()
	}
	fail()
	check(pieceCounts{failures: 1, spans: 2})
	fail()
	write(good)
	check(pieceCounts{failures: 2, repeats: 1, spans: 4})
	verify(true)
	verify(true)
	check(pieceCounts{failures: 2, repeats: 1, spans: 4, completions: 1})
	fail()
	check(pieceCounts{failures: 3, repeats: 2, afterCompletion: 1, spans: 6, completions: 1})

	// The torrent can disappear before the asynchronous hook looks it up.
	stubSpans(t, func(string, int64, int64) []torr.FileSpan { return nil })
	verify(false)
	waitUntil(t, "unmapped failure", func() bool { return pieceFailuresUnmapped.Load() > base.unmapped })
	check(pieceCounts{failures: 4, repeats: 3, afterCompletion: 1, spans: 6, completions: 1, unmapped: 1})
	if len(timers.scheduled()) != 0 {
		t.Fatal("unmapped failure scheduled cleanup")
	}
}
