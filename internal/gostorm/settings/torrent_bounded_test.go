package settings

import (
	"testing"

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
