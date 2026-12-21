package settings

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

func TestBoundedTorrentRecordReadLeavesPlaybackCacheAlone(t *testing.T) {
	withFreshDB(t, t.TempDir())
	db := NewTDB().(*TDB)
	router := NewXPathDBRouter()
	if err := router.RegisterRoute(db, ""); err != nil {
		t.Fatal(err)
	}
	cache := NewDBReadCache(router).(*DBReadCache)
	tdb = cache
	hash := metainfo.Hash{1}
	raw := []byte(`{"Title":"a stored title"}`)
	if err := db.trySet("Torrents", hash.HexString(), raw); err != nil {
		t.Fatal(err)
	}
	if record := GetTorrentBounded(hash, len(raw)-1); record != nil {
		t.Fatalf("oversize Bolt record returned: %v", record)
	}
	if record := GetTorrentBounded(hash, len(raw)); record == nil || record.Title != "a stored title" {
		t.Fatalf("bounded read did not return the exact-size record: %v", record)
	}
	if n := cache.dataCache.len(); n != 0 {
		t.Fatalf("bounded read populated %d cache records", n)
	}

	if record := GetTorrent(hash); record == nil {
		t.Fatal("ordinary read did not return the record")
	}
	secondKey := cache.makeDataCacheKey("Torrents", "other")
	cache.dataCache.put(secondKey, []byte(`{}`))
	front := cache.dataCache.order.Front()
	if record := GetTorrentBounded(hash, len(raw)-1); record != nil {
		t.Fatalf("oversize cached record returned: %v", record)
	}
	if record := GetTorrentBounded(hash, len(raw)); record == nil {
		t.Fatal("bounded cache lookup missed")
	}
	if cache.dataCache.order.Front() != front {
		t.Fatal("bounded lookup changed the cache eviction order")
	}
}

func TestStoredLookupRecovery(t *testing.T) {
	withFreshDB(t, t.TempDir())
	db := NewTDB().(*TDB)
	router := NewXPathDBRouter()
	if err := router.RegisterRoute(db, "Torrents"); err != nil {
		t.Fatal(err)
	}
	cache := NewDBReadCache(router).(*DBReadCache)
	tdb = cache
	hash := metainfo.Hash{3}
	raw, err := json.Marshal(TorrentDB{TorrentSpec: &torrent.TorrentSpec{InfoHash: hash}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.trySet("Torrents", hash.HexString(), raw); err != nil {
		t.Fatal(err)
	}
	db.CloseDB()
	logs := captureLog(t)
	if got := GetTorrent(hash); got != nil || cache.dataCache.len() != 0 {
		t.Error("failed bbolt view cached as an absent record")
	}
	for _, bound := range []int{0, len(raw)} {
		if _, err := LookupTorrent(hash, bound); !errors.Is(err, ErrStoreUnavailable) {
			t.Errorf("closed bbolt, bound %d: %v", bound, err)
		}
	}
	if logs.Len() != 0 {
		t.Error("failed lookup emitted raw backend diagnostics")
	}
	db.db, err = openBolt(db.Path + "/config.db")
	if err != nil {
		t.Fatal(err)
	}
	for _, bound := range []int{len(raw), 0} {
		if got, err := LookupTorrent(hash, bound); err != nil || got == nil {
			t.Fatalf("next request did not recover: %v", err)
		}
		if _, err := LookupTorrent(hash, len(raw)-1); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("oversize returned %v", err)
		}
	}
	cache.CloseDB()
	if _, err := LookupTorrent(hash, 0); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("closed cache: %v", err)
	}
}

func TestStoredLookupInvalidAndMissing(t *testing.T) {
	withFreshDB(t, t.TempDir())
	db := NewTDB().(*TDB)
	tdb = NewDBReadCache(db)
	hash := metainfo.Hash{4}
	if rec, err := LookupTorrent(hash, 0); rec != nil || err != nil {
		t.Fatal("absent bucket")
	}
	for i, raw := range []string{"", "null", "{}", "{", `{"InfoHash":"1111111111111111111111111111111111111111"}`} {
		hash[1] = byte(i)
		if rec, err := LookupTorrent(hash, 0); rec != nil || err != nil {
			t.Fatal("absent key")
		}
		if err := db.trySet("Torrents", hash.HexString(), []byte(raw)); err != nil {
			t.Fatal(err)
		}
		for _, bound := range []int{1024, 0} {
			if rec, err := LookupTorrent(hash, bound); rec != nil || !errors.Is(err, ErrInvalidRecord) {
				t.Errorf("record %d bound %d: %v", i, bound, err)
			}
		}
	}
}

func TestStoredLookupDuringInitialization(t *testing.T) {
	withFreshDB(t, t.TempDir())
	db := NewTDB()
	tdb = nil
	hash := metainfo.Hash{1}
	if _, err := LookupTorrent(hash, 0); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("uninitialized store: %v", err)
	}
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		<-start
		setupDatabaseRouting(db, nil, false)
		close(done)
	}()
	close(start)
	for _, limit := range []int{0, 1024} {
		if rec, err := LookupTorrent(hash, limit); rec != nil || err != nil && !errors.Is(err, ErrStoreUnavailable) {
			t.Error("wrong result during initialization")
		}
	}
	<-done
	if rec, err := LookupTorrent(hash, 0); rec != nil || err != nil {
		t.Fatal("store unavailable after initialization")
	}
}
