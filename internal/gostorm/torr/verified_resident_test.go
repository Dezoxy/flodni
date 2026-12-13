package torr

import (
	"bytes"
	"crypto/sha1"
	"testing"
	"time"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestVerifiedResidentRange(t *testing.T) {
	oldSettings := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = oldSettings })
	const pieceSize = 16 << 10
	const prefix = pieceSize - 2
	data := append(make([]byte, prefix), []byte("abcdef")...)
	first, last := sha1.Sum(data[:pieceSize]), sha1.Sum(data[pieceSize:])
	info, err := bencode.Marshal(metainfo.Info{
		Name: "resident-read", PieceLength: pieceSize, Pieces: append(first[:], last[:]...),
		Files: []metainfo.FileInfo{
			{Length: prefix, Path: []string{"z"}},
			{Length: 6, Path: []string{"a"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := torrstor.NewStorage(4 * pieceSize)
	defer storage.Close()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage, cfg.ListenPort = storage, 0
	cfg.DisableTrackers, cfg.NoDHT, cfg.NoDefaultPortForwarding, cfg.DisableUTP = true, true, true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	hash := live.InfoHash()
	cache := storage.GetCache(hash)
	if cache == nil {
		t.Fatal("no RAM cache")
	}
	cache.SetTorrent(live)
	tr := &Torrent{Torrent: live, Stat: state.TorrentWorking, cache: cache}
	// The production table's IDs follow sorted paths, whereas the bytes follow
	// metainfo order. The second file in the torrent has table ID 1.
	if fs := tr.Status().FileStats; len(fs) != 2 || fs[0].Length != 6 {
		t.Fatalf("unexpected canonical table: %v", fs)
	}
	btsMu.Lock()
	old := bts
	bts = &BTServer{client: client, storage: storage, torrents: map[metainfo.Hash]*Torrent{hash: tr}}
	btsMu.Unlock()
	defer InitApiHelper(old)

	verify := func(index int, data []byte) {
		t.Helper()
		piece := live.Piece(index)
		if n, err := piece.Storage().WriteAt(data, 0); n != len(data) || err != nil {
			t.Fatalf("seed RAM piece: n=%d err=%v", n, err)
		}
		piece.VerifyData()
		deadline := time.Now().Add(2 * time.Second)
		for !live.PieceState(index).Complete {
			if time.Now().After(deadline) {
				t.Fatal("RAM piece was not verified")
			}
			time.Sleep(time.Millisecond)
		}
	}
	miss := func(fileID int, size, off int64) {
		t.Helper()
		dst := []byte("----")
		if ReadVerifiedResident(hash.HexString(), fileID, size, off, dst) || string(dst) != "----" {
			t.Fatalf("range unexpectedly served or modified on miss: %q", dst)
		}
	}
	verify(0, data[:pieceSize])
	miss(1, 6, 1)
	verify(1, data[pieceSize:])
	for _, invalid := range [][3]int64{{0, 6, 1}, {2, 6, 1}, {1, 5, 1}, {1, 6, -1}, {1, 6, 3}} {
		miss(int(invalid[0]), invalid[1], invalid[2])
	}
	dst := make([]byte, 4)
	if !ReadVerifiedResident(hash.HexString(), 1, 6, 1, dst) || !bytes.Equal(dst, []byte("bcde")) {
		t.Fatalf("verified range mismatch: %q", dst)
	}
	if cache.GetUseReaders() != 0 || !tr.expiredTime.IsZero() {
		t.Fatal("resident read created a reader or extended torrent expiry")
	}
	// The storage API can be written while its Complete bit is still true.
	// Such a write invalidates resident proof until a new successful hash.
	if n, err := live.Piece(1).Storage().WriteAt([]byte("X"), 0); n != 1 || err != nil {
		t.Fatalf("change completed piece: n=%d err=%v", n, err)
	}
	if !live.PieceState(1).Complete {
		t.Fatal("test requires the engine to still report completion")
	}
	miss(1, 6, 1)
	tr.muTorrent.Lock()
	tr.Stat = state.TorrentClosed
	tr.muTorrent.Unlock()
	miss(1, 6, 1)
}
