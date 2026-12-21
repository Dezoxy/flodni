package torr

import (
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

// A wake saves the torrent only while its metadata is missing: a save on every
// wake snapshots peers under the client lock during playback, and the expiry save
// keeps the peer list current.
func TestSaveMetadataIfMissingSavesOnlyWithoutMetadata(t *testing.T) {
	warmupFixture(t)
	// The package shares a test database. Use private keys and leave them
	// empty for the next run, including the save debounce.
	withInfo := metainfo.HashBytes([]byte(t.Name() + "/with"))
	withoutInfo := metainfo.HashBytes([]byte(t.Name() + "/without"))
	for _, h := range []metainfo.Hash{withInfo, withoutInfo} {
		if GetTorrentDB(h) != nil {
			t.Fatal("expected an empty fixture")
		}
		t.Cleanup(func() {
			lastSaveTimes.Delete(h)
			if err := RemTorrentDB(h); err != nil {
				t.Error(err)
			}
		})
	}

	have := register(bts, &torrent.TorrentSpec{InfoHash: withInfo, InfoBytes: []byte("info")})
	SaveMetadataIfMissing(have)
	if GetTorrentDB(withInfo) != nil {
		t.Error("a wake with metadata present saved the torrent")
	}

	missing := register(bts, &torrent.TorrentSpec{InfoHash: withoutInfo})
	SaveMetadataIfMissing(missing)
	if GetTorrentDB(withoutInfo) == nil {
		t.Error("a wake without metadata did not save the torrent")
	}

	SaveMetadataIfMissing(nil) // must not panic
}
