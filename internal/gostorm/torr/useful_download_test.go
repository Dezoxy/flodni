package torr

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestUsefulDownloadBytesCumulative(t *testing.T) {
	bt := NewBTS()
	start := UsefulDownloadBytes()
	for _, sample := range []struct {
		useful int64
		want   uint64
	}{
		{0, 0}, {8192, 8192}, {8192, 8192}, {8200, 8200},
		{-1, 8200}, {8100, 8200}, {8201, 8201},
	} {
		var stats torrent.ConnStats
		stats.BytesRead.Add(30000)
		stats.BytesReadData.Add(20000)
		stats.BytesReadUsefulData.Add(sample.useful)
		bt.sampleUsefulDownload(stats)
		if got := UsefulDownloadBytes() - start; got != sample.want {
			t.Fatalf("useful sample %d added up to %d bytes, want %d", sample.useful, got, sample.want)
		}
	}
}

// Two loopback torrents finish and drop before the first tick. Their client
// still has the payload when the engine disconnects for a settings rebuild.
func TestUsefulDownloadBytesAtDisconnect(t *testing.T) {
	start := UsefulDownloadBytes()
	bt := NewBTS()
	seedDir := t.TempDir()
	seedStore := storage.NewFileWithCompletion(seedDir, storage.NewMapPieceCompletion())
	targetStore := storage.NewFileWithCompletion(t.TempDir(), storage.NewMapPieceCompletion())
	seed := newStoredPeerTestClient(t, seedStore, true)
	bt.client = newStoredPeerTestClient(t, targetStore, false)
	deadline := time.After(10 * time.Second)
	var downloads []*torrent.Torrent
	const size = 16 << 10
	for _, name := range []string{"a", "b"} {
		data := bytes.Repeat([]byte(name), size)
		if err := os.WriteFile(filepath.Join(seedDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		_, raw := storedPieceFixtureInfo(t, metainfo.Info{Name: name, Length: size, PieceLength: size}, data)
		meta := &metainfo.MetaInfo{InfoBytes: raw}
		seeded, err := seed.AddTorrent(meta)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-seeded.Complete.On():
		case <-deadline:
			t.Fatal("seeder did not verify")
		}
		live, err := bt.client.AddTorrent(meta)
		if err != nil {
			t.Fatal(err)
		}
		live.AddClientPeer(seed)
		live.DownloadAll()
		downloads = append(downloads, live)
	}
	for _, live := range downloads {
		select {
		case <-live.Complete.On():
		case <-deadline:
			t.Fatal("loopback download did not finish")
		}
		live.Drop()
	}
	bt.Disconnect()
	bt.Disconnect()
	if got := UsefulDownloadBytes() - start; got != 2*size {
		t.Fatalf("disconnect accounted for %d useful bytes, want %d", got, 2*size)
	}

	// The replacement client starts its own cumulative count from zero.
	var next torrent.ConnStats
	next.BytesReadUsefulData.Add(17)
	bt.sampleUsefulDownload(next)
	if got := UsefulDownloadBytes() - start; got != 2*size+17 {
		t.Fatalf("after client reset got %d useful bytes, want %d", got, 2*size+17)
	}
}
