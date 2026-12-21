package native

import (
	"strings"
	"testing"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// A cold process has no settings DB. A RAM miss must work before it opens.
func TestFilePiecesMissNeedsNoDatabase(t *testing.T) {
	torr.InitApiHelper(torr.NewBTS())
	t.Cleanup(func() { torr.InitApiHelper(nil) })
	if FilePieces(strings.Repeat("a", 40), 1, 0, 1) != nil {
		t.Fatal("unexpected pieces on an empty server")
	}
}

func TestFilePiecesConcurrentClose(t *testing.T) {
	old := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = old })
	const pieceSize = 16 << 10
	info, err := bencode.Marshal(metainfo.Info{
		Name: "files", PieceLength: pieceSize, Pieces: make([]byte, 40),
		Files: []metainfo.FileInfo{
			{Path: []string{"part10"}, Length: pieceSize - 1},
			{Path: []string{"part2"}, Length: 2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := torrstor.NewStorage(4 * pieceSize)
	t.Cleanup(func() { _ = storage.Close() })
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage, cfg.ListenPort = storage, 0
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.DisableTrackers, cfg.NoDHT, cfg.DisablePEX, cfg.NoDefaultPortForwarding = true, true, true, true
	cfg.DisableIPv6, cfg.DisableUTP = true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	wrapper := &torr.Torrent{Torrent: live, Stat: state.TorrentWorking}
	// In canonical file-ID order part2 comes first, but starts one byte
	// before the second piece. A snapshot must retain the real offset.
	check := func(m *FilePieceMap) {
		if m == nil || m.First != 0 || m.PieceLen != pieceSize || m.FileOffset != pieceSize-1 || len(m.Complete) != 2 {
			t.Errorf("unexpected file pieces: %+v", m)
		}
	}
	check(filePieces(wrapper, 1, 0, 2))
	check(filePiecesBounded(live.Files()[1], 0, 2, 2))
	if filePiecesBounded(live.Files()[1], 0, 2, 1) != nil {
		t.Error("two-piece snapshot exceeded the bound")
	}
	if live.Files()[0].Offset() != 0 {
		t.Error("observation reordered engine files")
	}
	if filePieces(wrapper, 3, 0, 2) != nil {
		t.Error("unknown file ID resolved")
	}
	// A concurrent first Status can also build its sorted ID table.
	doneStatus := make(chan struct{})
	go func() {
		defer close(doneStatus)
		wrapper.Status()
	}()
	check(filePieces(wrapper, 1, 0, 2))
	<-doneStatus
	check(filePieces(wrapper, 1, 0, 2))
	// Race a read of the held wrapper with Close clearing its engine
	// pointer. A snapshot from before the close or a miss is valid.
	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-start
		if m := filePieces(wrapper, 1, 0, 2); m != nil {
			check(m)
		}
	}()
	close(start)
	wrapper.Close()
	<-done
	if filePieces(wrapper, 1, 0, 2) != nil {
		t.Error("closed wrapper reported pieces")
	}
}
