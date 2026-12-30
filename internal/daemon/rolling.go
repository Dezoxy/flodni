package daemon

import (
	"slices"
	"sync"
	"sync/atomic"

	"flodni/internal/readahead"
	"flodni/internal/rolling"
)

type rollingStore interface {
	Offer(rolling.Key, int64, int64)
	Forget(rolling.Key)
	Trim(rolling.Key, int64)
	ReadAt(rolling.Key, int64, []byte) bool
	CoveredRun(rolling.Key, int64, int64) int64
	Bytes(rolling.Key) int64
	Stats() rolling.Stats
}

type rollingCache struct {
	store rollingStore
	// Serialize offers with final close and replacement. No engine call,
	// playback lock or filesystem operation under mu.
	mu    sync.Mutex
	files map[string]rolling.Key
}

var activeRolling atomic.Pointer[rollingCache]

func newRollingCache(store rollingStore) *rollingCache {
	return &rollingCache{store: store, files: make(map[string]rolling.Key)}
}

func rollingStats() (rolling.Stats, bool) {
	if c := activeRolling.Load(); c != nil {
		return c.store.Stats(), true
	}
	return rolling.Stats{}, false
}

func rollingKey(path string, source *readahead.Source) rolling.Key {
	hash, id, size, gen := source.Identity()
	return rolling.Key{Path: path, Hash: hash, File: id, Size: size, Generation: gen}
}

// Source.Identity takes only the RAM shard's read lock. Eviction can run
// from a handle's own write, so it must never acquire a handle mutex.
func liveRollingKey(path string, generation uint64) (key rolling.Key) {
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.path == path && !h.released.Load() && !h.wakeRefused.Load() {
			if actual := rollingKey(path, h.ram); actual.Generation == generation &&
				actual.Hash != "" && actual.File > 0 && actual.Size == h.size {
				key = actual
				return false
			}
		}
		return true
	})
	return key
}

// Called after the evicted shard is unlocked. Never persist the responsive
// bytes from RAM. Offer only coordinates to the bounded verification worker.
func rollingDisplaced(path string, generation uint64, start, end int64) {
	c := activeRolling.Load()
	if c == nil || generation == 0 || start < 0 || start >= end {
		return
	}
	positions := playbackOffsets(path)
	if len(positions) == 0 {
		return
	}
	start = max(start, slices.Min(positions))
	if start >= end {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := liveRollingKey(path, generation)
	if end > key.Size {
		return
	}
	if old, ok := c.files[path]; ok && old != key {
		c.store.Forget(old)
	}
	c.files[path] = key
	c.store.Offer(key, start, end)
}

func verifyRolling(key rolling.Key, off int64, dst []byte) bool {
	current := func() bool {
		positions := playbackOffsets(key.Path)
		return len(positions) > 0 && off >= slices.Min(positions) && liveRollingKey(key.Path, key.Generation) == key
	}
	return current() && copyVerifiedResident(key.Hash, key.File, key.Size, off, dst) && current()
}

// A late release, unlink or rebind can race a new open. Keep any generation
// still owned by another reader, even if its pump has already exited.
func pruneRolling(path string) {
	c := activeRolling.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if key, ok := c.files[path]; ok && liveRollingKey(path, key.Generation) != key {
		delete(c.files, path)
		c.store.Forget(key)
	}
}

func rollingProgress(h *MkvHandle) {
	c := activeRolling.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	key, ok := c.files[h.path]
	c.mu.Unlock()
	if !ok || key != rollingKey(h.path, h.ram) {
		return
	}
	// The furthest reader can seek ahead while an earlier one still
	// needs the displaced chunks. Only consume their common prefix.
	if positions := playbackOffsets(h.path); len(positions) > 0 {
		c.store.Trim(key, slices.Min(positions))
	}
}

const rollingFileBytes = rolling.FileBytes

// A backward seek can leave the entire file allowance far beyond the
// new position. Preserve a cached landing and any other active reader.
func rollingBackseek(h *MkvHandle, off int64) {
	c := activeRolling.Load()
	if c == nil || !h.isPrimaryHandle.Load() {
		return
	}
	positions := playbackOffsets(h.path)
	if len(positions) != 1 || positions[0] != off {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if key, ok := c.files[h.path]; ok && key == rollingKey(h.path, h.ram) && c.store.CoveredRun(key, off, off+1) == 0 {
		delete(c.files, h.path)
		c.store.Forget(key)
	}
}
