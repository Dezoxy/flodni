package torr

import (
	"sync"
	"testing"
	"time"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent/metainfo"
)

func TestTryTelemetryFile(t *testing.T) {
	oldSettings := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = oldSettings })
	storage := torrstor.NewStorage(4 * 16384)
	t.Cleanup(func() { _ = storage.Close() })
	client := newStoredPeerTestClient(t, storage, false)
	hash, raw := storedPieceFixtureInfo(t, metainfo.Info{
		Name: "telemetry", PieceLength: 16384,
		Files: []metainfo.FileInfo{
			{Path: []string{"z"}, Length: 4},
			{Path: []string{"a"}, Length: 2},
		},
	}, []byte("abcdef"))
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: raw})
	if err != nil {
		t.Fatal(err)
	}
	tr := &Torrent{Torrent: live, Stat: state.TorrentWorking}
	server := &BTServer{torrents: map[metainfo.Hash]*Torrent{hash: tr}}
	btsMu.Lock()
	old := bts
	bts = server
	btsMu.Unlock()
	t.Cleanup(func() { InitApiHelper(old) })

	key := hash.HexString()
	if TryTelemetryFile(key, 1) != nil || tr.cachedFileStats != nil || live.Files()[0].Offset() != 0 {
		t.Fatal("lookup built a missing table or sorted the files")
	}
	tr.Status()
	if f := TryTelemetryFile(key, 1); f == nil || f.Offset() != 4 || f.Length() != 2 || !tr.expiredTime.IsZero() {
		t.Fatal("lookup missed the sorted file or extended expiry")
	}
	for name, lock := range map[string]sync.Locker{"global": &btsMu, "server": &server.mu, "torrent": &tr.muTorrent} {
		t.Run(name, func(t *testing.T) {
			lock.Lock()
			done := make(chan bool, 1)
			go func() { done <- TryTelemetryFile(key, 1) != nil }()
			select {
			case found := <-done:
				lock.Unlock()
				if found {
					t.Error("observed file under contended lock")
				}
			case <-time.After(time.Second):
				lock.Unlock()
				<-done
				t.Fatal("telemetry waited on the read path")
			}
		})
	}
	for _, entry := range []*state.TorrentFileStat{
		nil, {Id: 2, Path: "telemetry/a", Length: 2}, {Id: 1, Path: "telemetry/z", Length: 4},
		{Id: 1, Path: "telemetry/a", Length: 3},
	} {
		tr.cachedFileStats[0] = entry
		if TryTelemetryFile(key, 1) != nil {
			t.Error("accepted a missing or mismatched cached entry")
		}
	}
}
