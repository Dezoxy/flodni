package torrstor

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"flodni/internal/gostorm/settings"
)

// newMetricsTestCache starts a client with a 40-piece torrent of 1 MiB pieces and a cache capped
// at 6 MiB. The 8 MiB head and tail of the file are never evicted, so the pieces the script
// evicts sit in the middle.
func newMetricsTestCache(t *testing.T) (*torrent.Torrent, *Cache) {
	t.Helper()
	const pieceLen = 1 << 20
	const pieces = 40
	info := metainfo.Info{PieceLength: pieceLen, Length: pieces * pieceLen, Name: "x", Pieces: make([]byte, 20*pieces)}
	return newMetricsTestCacheFor(t, info)
}

func newMetricsTestCacheFor(t *testing.T, info metainfo.Info) (*torrent.Torrent, *Cache) {
	t.Helper()
	pieceLen := info.PieceLength
	oldSets := settings.BTsets
	settings.BTsets = &settings.BTSets{CacheSize: 6 * pieceLen, ReaderReadAHead: 50, ConnectionsLimit: 8}
	t.Cleanup(func() { settings.BTsets = oldSets })

	stor := NewStorage(6 * pieceLen)
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = stor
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

	ib, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	tor, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: ib})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tor.GotInfo():
	case <-time.After(5 * time.Second):
		t.Fatal("no info")
	}
	cache := stor.GetCache(tor.InfoHash())
	if cache == nil {
		t.Fatal("no cache")
	}
	cache.SetTorrent(tor)
	// Last cleanup, so it runs first: stop the cache and wait for its goroutines before the
	// settings are restored and the next test writes package state they read.
	t.Cleanup(func() {
		_ = cache.Close()
		cache.bg.Wait()
	})
	return tor, cache
}

// fetch writes n bytes at the start of a piece the way the engine does, and stamps an access time
// so the eviction order is the script's, not the clock's.
func fetch(t *testing.T, c *Cache, id int, n int, accessed int64) {
	t.Helper()
	if _, err := c.pieces[id].WriteAt(make([]byte, n), 0); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt64(&c.pieces[id].Accessed, accessed)
}

// A scripted read, seek and eviction sequence: the counter counts only bytes fetched again for a
// piece that had completed before and was evicted, and the gauge counts partial pieces outside
// every reader's window.
func TestRefetchedBytesAndStrandedPartial(t *testing.T) {
	const mib = int64(1 << 20)
	tor, c := newMetricsTestCache(t)
	r := c.NewReader(tor.Files()[0])
	// Runs before the cache's cleanup, which waits for what this starts.
	t.Cleanup(func() { c.CloseReader(r) })
	if _, err := r.Seek(20*mib, 0); err != nil { // window: pieces 17..22
		t.Fatal(err)
	}

	refetched0 := RefetchedBytes()
	delta := func() int64 { return RefetchedBytes() - refetched0 }

	// Three complete pieces behind the reader, a half-written one behind it and one inside the window.
	for i, id := range []int{10, 11, 12} {
		fetch(t, c, id, int(mib), int64(i+1))
		if err := c.pieces[id].MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	fetch(t, c, 13, int(mib/2), 50)
	fetch(t, c, 21, int(mib/2), 50)
	if got := c.strandedPartialBytes(); got != mib/2 {
		t.Errorf("stranded before eviction = %d, want %d (piece 13 only; 21 is in the window)", got, mib/2)
	}
	if got := delta(); got != 0 {
		t.Errorf("refetched after first fetches = %d, want 0", got)
	}

	// Four more pieces bring the total to 8 MiB. The two oldest complete pieces go.
	for _, id := range []int{25, 26, 27, 28} {
		fetch(t, c, id, int(mib), 100+int64(id))
		if err := c.pieces[id].MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int{10, 11} {
		if atomic.LoadInt64(&c.pieces[id].Size) != 0 || c.pieces[id].Complete.Load() {
			t.Fatalf("setup: piece %d not evicted (size %d)", id, atomic.LoadInt64(&c.pieces[id].Size))
		}
	}
	if got := delta(); got != 0 {
		t.Errorf("refetched after eviction = %d, want 0 (eviction is not a fetch)", got)
	}

	// Fetch piece 10 again in full and piece 11 by half: 1.5 MiB came twice. Finishing piece 13,
	// which never completed, is not a refetch.
	fetch(t, c, 10, int(mib), 200)
	fetch(t, c, 11, int(mib/2), 200)
	if _, err := c.pieces[13].WriteAt(make([]byte, mib/2), mib/2); err != nil {
		t.Fatal(err)
	}
	if got, want := delta(), mib+mib/2; got != want {
		t.Errorf("refetched = %d, want %d", got, want)
	}

	// Piece 10 is now whole but not complete, 11 and 13 are partial, 21 is partial in the window.
	// All of 10, 11 and 13 lie outside it: 1 + 0.5 + 1 MiB.
	if got, want := c.strandedPartialBytes(), mib+mib/2+mib; got != want {
		t.Errorf("stranded = %d, want %d", got, want)
	}

	// Seek to 10 MiB: the window is the readahead (the 5.1 MiB protected share) ahead of the
	// reader and nothing behind it, pieces 10..15. It takes in 10, 11 and 13 and leaves 21 behind.
	if _, err := r.Seek(10*mib, 0); err != nil {
		t.Fatal(err)
	}
	if got, want := c.strandedPartialBytes(), mib/2; got != want {
		t.Errorf("stranded after seek = %d, want %d (piece 21)", got, want)
	}
}

// A cache that closes is no longer sampled.
func TestStrandedPartialBytesSkipsClosedCache(t *testing.T) {
	_, c := newMetricsTestCache(t)
	fetch(t, c, 12, 1<<20, 1)
	if got := StrandedPartialBytes(); got != 1<<20 {
		t.Fatalf("stranded = %d, want %d", got, 1<<20)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if got := StrandedPartialBytes(); got != 0 {
		t.Errorf("stranded after Close = %d, want 0", got)
	}
}

func TestCacheMemoryTracksAllocatedPiecesAndFreelist(t *testing.T) {
	const size = 1024
	prev := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = prev })
	c := NewCache(4*size, nil)
	c.Init(&metainfo.Info{PieceLength: size, Length: 2*size + 3, Pieces: make([]byte, 60)}, metainfo.Hash{})
	t.Cleanup(func() { _ = c.Close() })
	check := func(complete, partial, free, completePayload, partialPayload int64) {
		t.Helper()
		m := CacheMemory()
		if m.CompleteCapacity != complete || m.PartialCapacity != partial || m.FreeBytes != free ||
			m.CompleteBytes != completePayload || m.PartialBytes != partialPayload {
			t.Fatalf("snapshot %+v, want capacity %d/%d/%d and payload %d/%d", m, complete, partial, free, completePayload, partialPayload)
		}
	}
	check(0, 0, 0, 0, 0)
	fetch(t, c, 0, 0, time.Now().Unix())
	check(0, size, 0, 0, 0)
	fetch(t, c, 1, 1, time.Now().Unix())
	fetch(t, c, 2, 3, time.Now().Unix())
	fetch(t, c, 2, 3, time.Now().Unix()) // an overlap cannot exceed the short final piece
	check(0, 3*size, 0, 0, 4)
	if err := c.pieces[2].MarkComplete(); err != nil {
		t.Fatal(err)
	}
	check(size, 2*size, 0, 3, 1)
	if err := c.pieces[2].MarkNotComplete(); err != nil {
		t.Fatal(err)
	}
	check(0, 3*size, 0, 0, 4)
	for _, p := range c.pieces {
		p.mPiece.Release()
	}
	check(0, 0, 2*size, 0, 0)
	fetch(t, c, 0, 1, time.Now().Unix())
	check(0, size, size, 0, 1)

	// Scraping during release and reuse must not read the buffer itself.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			c.pieces[0].mPiece.Release()
			_, _ = c.pieces[0].WriteAt([]byte{1}, 0)
		}
	}()
	for range 200 {
		m := CacheMemory()
		if m.PartialBytes > m.PartialCapacity || m.FreeBytes < 0 {
			t.Errorf("inconsistent piece sample %+v", m)
		}
	}
	<-done
	check(0, size, size, 0, 1)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	check(0, 0, 0, 0, 0)
}
