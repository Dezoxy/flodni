package torr

import (
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// windowStorage is file storage that runs once on the first piece Completion(): the engine asks
// for it from onSetInfo, after it set its info pointer and before it closes GotInfo.
type windowStorage struct {
	storage.ClientImpl
	once sync.Once
	fn   func()
}

func (w *windowStorage) OpenTorrent(info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	ti, err := w.ClientImpl.OpenTorrent(info, ih)
	if err != nil {
		return ti, err
	}
	inner := ti.Piece
	ti.Piece = func(p metainfo.Piece) storage.PieceImpl {
		return &windowPiece{PieceImpl: inner(p), w: w}
	}
	return ti, nil
}

type windowPiece struct {
	storage.PieceImpl
	w *windowStorage
}

func (p *windowPiece) Completion() storage.Completion {
	p.w.once.Do(p.w.fn)
	return p.PieceImpl.Completion()
}

func newInfoReadyClient(t *testing.T, st storage.ClientImpl) *torrent.Client {
	t.Helper()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = st
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableUTP = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

func infoReadyBytes(t *testing.T) []byte {
	t.Helper()
	const pieceLen, pieces = 16 << 10, 2
	b, err := bencode.Marshal(metainfo.Info{Name: "x", Length: pieces * pieceLen, PieceLength: pieceLen, Pieces: make([]byte, 20*pieces)})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInfoReadyFollowsInstalledInfo(t *testing.T) {
	if InfoReady(nil) {
		t.Fatal("a nil torrent is ready")
	}
	cl := newInfoReadyClient(t, storage.NewFile(t.TempDir()))
	ib := infoReadyBytes(t)
	tor, _ := cl.AddTorrentInfoHash(metainfo.HashBytes(ib))
	if InfoReady(tor) {
		t.Fatal("a torrent added by hash only is ready")
	}
	if err := tor.SetInfoBytes(ib); err != nil {
		t.Fatal(err)
	}
	if !InfoReady(tor) {
		t.Fatal("a torrent with its info installed is not ready")
	}
	w := &Torrent{Torrent: tor}
	if len(w.Files()) != 1 || w.Length() != 2*(16<<10) {
		t.Fatalf("ready torrent: files=%d length=%d", len(w.Files()), w.Length())
	}
}

// Between the engine setting its info pointer and closing GotInfo, Info() is non-nil but the
// install is not finished; the wrapper must answer as if there were no info yet. Only lock-free
// calls here: the client lock is held.
func TestInfoReadyWindowBeforeGotInfo(t *testing.T) {
	ib := infoReadyBytes(t)
	var (
		tor      *torrent.Torrent
		ran      bool
		infoSet  bool
		ready    bool
		nfiles   int
		length   int64
		observed = make(chan struct{})
	)
	ws := &windowStorage{ClientImpl: storage.NewFile(t.TempDir())}
	ws.fn = func() {
		defer close(observed)
		ran = true
		infoSet = tor.Info() != nil
		ready = InfoReady(tor)
		w := &Torrent{Torrent: tor}
		nfiles = len(w.Files())
		length = w.Length()
	}
	cl := newInfoReadyClient(t, ws)
	tor, _ = cl.AddTorrentInfoHash(metainfo.HashBytes(ib))
	if err := tor.SetInfoBytes(ib); err != nil {
		t.Fatal(err)
	}
	select {
	case <-observed:
	case <-time.After(5 * time.Second):
		t.Fatal("the storage callback never ran")
	}
	if !ran || !infoSet {
		t.Fatalf("setup: callback ran=%v, info set=%v; the window was not reached", ran, infoSet)
	}
	if ready {
		t.Error("InfoReady is true before GotInfo closed")
	}
	if nfiles != 0 {
		t.Errorf("Files() returned %d files before GotInfo closed, want none", nfiles)
	}
	if length != 0 {
		t.Errorf("Length() = %d before GotInfo closed, want 0", length)
	}
	if !InfoReady(tor) {
		t.Error("InfoReady is false after SetInfoBytes returned")
	}
}
