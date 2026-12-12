package torr

import (
	"context"
	"crypto/sha1"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Exercise the real engine without a peer. Piece zero is already verified,
// piece two must be requested, and cancellation must remove that request.
func TestSwarmProbeSchedulesOnlyTargetAndReleasesIt(t *testing.T) {
	const piece = 16 << 10
	const size = 5 * piece
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), make([]byte, size), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = storage.NewFile(dir)
	cfg.ListenPort = 0
	cfg.DisableTrackers, cfg.NoDHT, cfg.NoDefaultPortForwarding, cfg.DisableUTP = true, true, true, true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	hashes := make([]byte, 5*sha1.Size)
	sum := sha1.Sum(make([]byte, piece))
	copy(hashes, sum[:])
	info, err := bencode.Marshal(metainfo.Info{Name: "x", Length: size, Pieces: hashes, PieceLength: piece, Private: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	tor, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	tor.VerifyData()
	tr := &Torrent{Torrent: tor}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	buf := make([]byte, piece)
	if _, err := tr.ProbeRange(ctx, 1, size-1, 0, buf, time.Second); !errors.Is(err, ErrProbeFile) {
		t.Fatalf("mismatched size got %v", err)
	}
	if _, err := tr.ProbeRange(ctx, 2, size, 0, buf, time.Second); !errors.Is(err, ErrProbeFile) {
		t.Fatalf("unknown index got %v", err)
	}
	if result, err := tr.ProbeRange(ctx, 1, size, 0, buf, time.Second); err != nil || !result.Cached {
		t.Fatalf("cached range got %+v, %v", result, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := tr.ProbeRange(ctx, 1, size, 2*piece, buf, 4*time.Second)
		done <- err
	}()
	for tor.PieceState(2).Priority == torrent.PiecePriorityNone {
		select {
		case err := <-done:
			t.Fatalf("probe ended without scheduling a read: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	for _, i := range []int{1, 3, 4} {
		if tor.PieceState(i).Priority != torrent.PiecePriorityNone {
			t.Errorf("probe also requested piece %d", i)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("probe returned %v", err)
	}
	if tor.PieceState(2).Priority != torrent.PiecePriorityNone {
		t.Error("probe left its piece request behind")
	}
}

type testProbeReader struct {
	torrent.Reader
	pos   int64
	ahead torrent.ReadaheadFunc
	delay time.Duration
}

func (r *testProbeReader) SetReadaheadFunc(f torrent.ReadaheadFunc) { r.ahead = f }
func (r *testProbeReader) Seek(off int64, whence int) (int64, error) {
	time.Sleep(r.delay)
	if whence != io.SeekStart {
		return 0, errors.New("unexpected seek")
	}
	r.pos = off
	return off, nil
}
func (r *testProbeReader) ReadContext(ctx context.Context, b []byte) (int, error) {
	if r.delay > 0 {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r.ahead(torrent.ReadaheadContext{CurrentPos: r.pos}) != int64(len(b)) {
		return 0, errors.New("reader escaped the requested range")
	}
	n := min(3, len(b))
	r.pos += int64(n)
	if n == len(b) {
		return n, io.EOF
	}
	return n, nil
}

func TestSwarmProbeDeadlineStartsAfterSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			setup, wantRead time.Duration
		}{
			{30 * time.Second, 25 * time.Second},
			{51 * time.Second, 0}, // insufficient budget left for a full read
			{76 * time.Second, 0}, // deadline expired during setup
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
			r := &testProbeReader{delay: tc.setup}
			_, elapsed, err := readProbe(ctx, r, 100, make([]byte, 7), 25*time.Second)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || elapsed != tc.wantRead {
				t.Fatalf("setup %s, read %s, err %v, want read %s", tc.setup, elapsed, err, tc.wantRead)
			}
		}
	})
}

func TestSwarmProbeReadStrictAndBounded(t *testing.T) {
	r := &testProbeReader{}
	buf := make([]byte, 7)
	if n, _, err := readProbe(context.Background(), r, 100, buf, time.Second); err != nil || n != len(buf) || r.pos != 107 {
		t.Fatalf("read %d, position %d: %v", n, r.pos, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, _, err := readProbe(ctx, r, 100, buf, time.Second); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read %d: %v", n, err)
	}
}

// Dezoxy fork: the pieces a block depends on, for the verification gate.
func TestPieceSpan(t *testing.T) {
	const pl = 16 << 20
	cases := []struct {
		off, n      int64
		first, last int
		ok          bool
	}{
		{0, 1, 0, 0, true},
		{pl - 1, 2, 0, 1, true},  // straddles a boundary: both pieces
		{3 * pl, pl, 3, 3, true}, // exactly one piece
		{5*pl + 10, 4 << 20, 5, 5, true},
		{0, 0, 0, 0, false},
		{-1, 10, 0, 0, false},
	}
	for _, c := range cases {
		first, last, ok := pieceSpan(c.off, c.n, pl)
		if first != c.first || last != c.last || ok != c.ok {
			t.Errorf("pieceSpan(%d, %d) = %d, %d, %v; want %d, %d, %v", c.off, c.n, first, last, ok, c.first, c.last, c.ok)
		}
	}
	if _, _, ok := pieceSpan(0, 10, 0); ok {
		t.Error("zero piece length accepted")
	}
}

func TestRangeVerifiedNilTorrent(t *testing.T) {
	var tr *Torrent
	if tr.RangeVerified(1, 0, 10) {
		t.Fatal("a missing torrent verified a range")
	}
}

func TestBoundedRangeEnd(t *testing.T) {
	cases := []struct {
		header string
		end    int64
		ok     bool
	}{
		{"bytes=0-511", 512, true},
		{"bytes=100-199", 200, true},
		{"bytes=900-2000", 1000, true}, // clamped to the file
		{"bytes=100-", 0, false},       // the pump: open-ended
		{"bytes=-500", 0, false},
		{"bytes=0-1,5-9", 0, false},
		{"bytes=9-1", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		end, ok := boundedRangeEnd(c.header, 1000)
		if end != c.end || ok != c.ok {
			t.Errorf("boundedRangeEnd(%q) = %d, %v; want %d, %v", c.header, end, ok, c.end, c.ok)
		}
	}
}

func TestVerifiedPiecesNilTorrent(t *testing.T) {
	var tr *Torrent
	if v, total := tr.VerifiedPieces(1, 0, 10); v != 0 || total != 0 {
		t.Fatalf("a missing torrent counted %d of %d pieces", v, total)
	}
}

func TestDeliveredAtNilTorrent(t *testing.T) {
	var tr *Torrent
	if at, n := tr.DeliveredAt(1, 0, 10); !at.IsZero() || n != 0 {
		t.Fatalf("a missing torrent reported a delivery: %v, %d", at, n)
	}
}

func TestFileLengthNilTorrent(t *testing.T) {
	var tr *Torrent
	if n, ok := tr.FileLength(1); ok || n != 0 {
		t.Fatalf("a missing torrent reported a length: %d, %v", n, ok)
	}
}

func TestParseStoredFilesKeepsTheEnginesIds(t *testing.T) {
	data := `{"GoStorm":{"Files":[{"id":1,"path":"c.mkv","length":10},{"id":2,"path":"a.mkv","length":20}]}}`
	got := parseStoredFiles(data)
	if len(got) != 2 || got[0].Id != 1 || got[0].Path != "c.mkv" || got[1].Id != 2 || got[1].Length != 20 {
		t.Fatalf("got %+v", got)
	}
	if parseStoredFiles("") != nil || parseStoredFiles("{}") != nil || parseStoredFiles("not json") != nil {
		t.Error("a record with no list gave one")
	}
}
