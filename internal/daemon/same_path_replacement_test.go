package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/lockmgr"
	"flodni/internal/metadb"
	"flodni/internal/registry"
	"flodni/internal/vfs"
)

// A replacement and a rollback both leave a current episode at the same path.
// Only an actual removal may unregister that path.
func TestSamePathReplacementKeepsCurrentEpisode(t *testing.T) {
	db := readabilityEnv(t, 3, true)
	useTestGlobals(t)
	withDirCache(t)
	registry.SetRegistryDB(db)
	t.Cleanup(func() { registry.SetRegistryDB(nil) })
	prevCache, prevLock := metaCache, globalLockManager
	metaCache = cache.NewLRUCache(1<<20, time.Minute)
	globalLockManager = lockmgr.NewLockManager(time.Minute)
	t.Cleanup(func() {
		globalLockManager.Stop()
		metaCache, globalLockManager = prevCache, prevLock
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "Show.S01E01_01234567.mkv")
	row := metadb.EpisodeEntry{
		EpisodeKey: "show_s01e01", FilePath: path, QualityScore: 5, Created: 42,
		Hash: "01234567aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	if err := db.UpsertEpisode(row.EpisodeKey, row); err != nil {
		t.Fatal(err)
	}
	session := servedSession(path)
	metaCache.Put(path, &vfs.Metadata{Path: path, Size: 1 << 30}, 128)
	generation := globalDirCache.Generation(dir)

	invalidateSyncReplacedPath(path)

	if current, ok, err := db.GetEpisode(row.EpisodeKey); err != nil || !ok || *current != row {
		t.Fatal("replacement lost the current episode")
	}
	_, cached := metaCache.Get(path)
	_, active := sessions.Load(path)
	_, resume := lastClosed.Load(path)
	if cached || active || resume || !session.closed.Load() || globalDirCache.Generation(dir) == generation {
		t.Fatal("replacement left stale playback or cache state")
	}

	invalidateSyncRemovedPath(path)
	if _, ok, err := db.GetEpisode(row.EpisodeKey); err != nil || ok {
		t.Fatal("removal did not unregister the episode")
	}
}

// Advance the stub at lock acquisition and inspect the cache at release.
// This catches a stale read before the lock or a late put after it.
func TestStartupHoldsReplacementLockThroughCachePut(t *testing.T) {
	useTestGlobals(t)
	previous := globalLockManager
	t.Cleanup(func() { globalLockManager = previous })

	root := t.TempDir()
	path := filepath.Join(root, "Show.S01E01_01234567.mkv")
	writeStub(t, path, rHash, 1<<30)
	globalLockManager = nil // standalone builders have no mounted lookup
	standalone := NewStartupCacheBuilder(root, cache.NewLRUCache(1<<20, time.Minute), logger)
	standalone.processFile(path)
	if m, ok := standalone.metaCache.Get(path); !ok || m.Size != 1<<30 {
		t.Fatal("startup without a lock manager did not cache the original stub")
	}

	globalLockManager = lockmgr.NewLockManager(time.Minute)
	t.Cleanup(globalLockManager.Stop)
	b := NewStartupCacheBuilder(root, cache.NewLRUCache(1<<20, time.Minute), logger)
	lock := b.lockPath
	if lock == nil {
		t.Fatal("startup missing the metadata lock")
	}
	released := false
	b.lockPath = func(p string) func() {
		if p != path {
			t.Fatal("locked the wrong path")
		}
		writeStub(t, path, "01234567aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 2<<30)
		unlock := lock(p)
		return func() {
			defer unlock()
			m, hit := b.metaCache.Get(p)
			if !hit || m.Size != 2<<30 || globalLockManager.Stats().TotalLocks != 1 {
				t.Fatal("startup did not read and cache the current stub under the shared lock")
			}
			released = true
		}
	}
	b.processFile(path)
	if !released || globalLockManager.Stats().TotalLocks != 0 {
		t.Fatal("startup did not release the metadata lock")
	}
}
