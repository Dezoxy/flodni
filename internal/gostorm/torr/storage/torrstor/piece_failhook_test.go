package torrstor

import (
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	torrenttypes "github.com/anacrolix/torrent/types"
)

type failedRange struct {
	hash   metainfo.Hash
	off, n int64
}

// failHookCache is a cache of four 1 MiB pieces over a 3.5 MiB torrent (the last piece is
// half a piece), the piece failure hook recording into the returned channel.
func failHookCache(t *testing.T) (*Cache, chan failedRange) {
	t.Helper()
	const pieceLen = int64(1 << 20)
	c := &Cache{
		capacity:      pieceLen * 8,
		pieceLength:   pieceLen,
		pieceCount:    4,
		totalLength:   3*pieceLen + pieceLen/2,
		hash:          metainfo.NewHashFromHex("0123456789abcdef0123456789abcdef01234567"),
		pieces:        make(map[int]*Piece),
		readers:       make(map[*Reader]struct{}),
		cleanTrigger:  make(chan struct{}, 1),
		cleanStop:     make(chan struct{}),
		localPriority: make(map[int]torrenttypes.PiecePriority),
	}
	t.Cleanup(func() { close(c.cleanStop) })
	for i := 0; i < c.pieceCount; i++ {
		p := &Piece{Id: i, cache: c, mPiece: &MemPiece{}}
		p.mPiece.piece = p
		c.pieces[i] = p
	}
	got := make(chan failedRange, 8)
	SetPieceFailHook(func(hash metainfo.Hash, off, n int64) { got <- failedRange{hash, off, n} })
	t.Cleanup(func() { SetPieceFailHook(nil) })
	ResetShield()
	t.Cleanup(ResetShield)
	return c, got
}

func TestMarkNotCompleteReportsTheRangeOfAPieceThatHadData(t *testing.T) {
	c, got := failHookCache(t)
	for _, tc := range []struct {
		id       int
		off, n   int64
		whatItIs string
	}{
		{1, 1 << 20, 1 << 20, "a whole piece"},
		{3, 3 << 20, 1 << 19, "the short last piece, clamped to the torrent's length"},
	} {
		c.pieces[tc.id].mPiece.buffer = make([]byte, c.pieceLength)
		_ = c.pieces[tc.id].MarkNotComplete()
		select {
		case r := <-got:
			if r.hash != c.hash || r.off != tc.off || r.n != tc.n {
				t.Errorf("%s: hook got (%v, %d, %d), want (%v, %d, %d)", tc.whatItIs, r.hash, r.off, r.n, c.hash, tc.off, tc.n)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: the hook never fired", tc.whatItIs)
		}
	}
}

// A piece with no buffer was evicted, not corrupted: the storage wrapper's read of an
// evicted piece reaches MarkNotComplete too, and must not drop anything.
func TestMarkNotCompleteStaysSilentForAnEvictedPiece(t *testing.T) {
	c, got := failHookCache(t)
	_ = c.pieces[2].MarkNotComplete()
	select {
	case r := <-got:
		t.Fatalf("the hook fired for an evicted piece: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
}

// The engine holds its client lock when it calls MarkNotComplete: the hook runs on its own
// goroutine, so a hook that blocks cannot hold the call up.
func TestMarkNotCompleteDoesNotWaitForTheHook(t *testing.T) {
	c, _ := failHookCache(t)
	release := make(chan struct{})
	SetPieceFailHook(func(metainfo.Hash, int64, int64) { <-release })
	defer close(release)
	c.pieces[0].mPiece.buffer = make([]byte, c.pieceLength)

	done := make(chan struct{})
	go func() { _ = c.pieces[0].MarkNotComplete(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MarkNotComplete waited for the hook")
	}
}
