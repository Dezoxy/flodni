package warmup

import (
	"path/filepath"
	"strings"
)

// WindowState is what the cache holds of one media file's two windows right now.
type WindowState struct {
	// HeadBytes is the contiguous bytes cached from offset 0 (head files are dense).
	// The cache does not know the media file's size, so whether the head is complete
	// is the caller's call: compare it with min(file size, FileSize).
	HeadBytes int64
	// TailBytes is the covered bytes inside the tail window.
	TailBytes int64
	// TailComplete reports that the whole tail window is covered, which is what
	// TailReady answers.
	TailComplete bool
}

// Windows lists the media files that have bytes in either window. It reads two
// in-memory indexes, takes no cache lock and makes no syscall, so it is cheap at tens
// of thousands of files; it is a best-effort snapshot, never a read-path decision.
// Per-file detail stays internal: the exported metrics are aggregates.
func (d *DiskWarmupCache) Windows() map[FileKey]WindowState {
	if d == nil {
		return nil
	}
	out := map[FileKey]WindowState{}
	// The head index ignores its 10 s TTL on purpose: an entry is replaced on every
	// write and deleted when its file is evicted, removed or found missing.
	d.sizeCache.Range(func(k, v any) bool {
		path := k.(string)
		if !strings.HasSuffix(path, warmupSuffix) {
			return true // tail paths keep the end of the last write here, not a size
		}
		size := v.(sizeEntry).size
		if size <= 0 {
			return true
		}
		key := splitCacheName(strings.TrimSuffix(filepath.Base(path), warmupSuffix))
		if key.FileIdx < 0 {
			return true
		}
		ws := out[key]
		ws.HeadBytes = size
		out[key] = ws
		return true
	})
	d.tailCoverage.Range(func(k, v any) bool {
		path := k.(string)
		if !strings.HasSuffix(path, tailSuffix) {
			return true
		}
		tr := v.(*tailRange)
		covered, _ := tr.snapshot()
		if covered <= 0 {
			return true // tailRangeFor makes empty trackers
		}
		key := splitCacheName(strings.TrimSuffix(filepath.Base(path), tailSuffix))
		if key.FileIdx < 0 {
			return true
		}
		ws := out[key]
		ws.TailBytes = covered
		ws.TailComplete = tr.complete()
		out[key] = ws
		return true
	})
	return out
}

// WarmCounts counts the files whose head reached the ready floor (the same bar
// HeadReady uses, so an aborted attempt's residue is not warm) and the files whose tail
// window is fully covered (TailReady). It reads the Windows snapshot, so it costs no
// syscall; nil-safe.
func (d *DiskWarmupCache) WarmCounts() (heads, tails int64) {
	for _, ws := range d.Windows() {
		if ws.HeadBytes >= headReadyFloor {
			heads++
		}
		if ws.TailComplete {
			tails++
		}
	}
	return heads, tails
}

// WindowsComplete reports whether both of a media file's windows are complete, and the
// file's size. It is the predicate FillWindows uses to skip a warm file, from the same
// two memory indexes as Windows: no lock, no syscall, so it can run on a read. The size
// comes from the tail tracker (written with every tail write, restored from the cover
// file), because the head cache does not know it; a file with no tail record is not
// complete. A file shorter than the head window is complete at its own size.
func (d *DiskWarmupCache) WindowsComplete(key FileKey) (bool, int64) {
	if d == nil {
		return false, 0
	}
	val, ok := d.tailCoverage.Load(d.tailPath(key.Hash, key.FileIdx))
	if !ok {
		return false, 0
	}
	tr := val.(*tailRange)
	size := tr.fileSize()
	if size <= 0 || !tr.complete() {
		return false, 0
	}
	head, ok := d.sizeCache.Load(d.filePath(key.Hash, key.FileIdx))
	if !ok || head.(sizeEntry).size < min(FileSize, size) {
		return false, 0
	}
	return true, size
}

// IndexedWindows looks up one file without reading the cache, creating a
// tracker or walking all spans. Only the tail index knows the media size.
// As with Windows, an index observation can race an eviction or a write.
func (d *DiskWarmupCache) IndexedWindows(key FileKey) (size int64, anyBytes, complete bool) {
	if d == nil {
		return 0, false, false
	}
	val, ok := d.tailCoverage.Load(d.tailPath(key.Hash, key.FileIdx))
	if !ok {
		return 0, false, false
	}
	tr := val.(*tailRange)
	tr.mu.Lock()
	size = tr.size
	// Sorted, merged spans can cover the entire window only in the first span.
	tail := len(tr.ranges) > 0
	full := tail && tr.window > 0 && tr.ranges[0].start == 0 && tr.ranges[0].end >= tr.window
	tr.mu.Unlock()
	if size <= 0 {
		return 0, false, false
	}
	var head int64
	if entry, ok := d.sizeCache.Load(d.filePath(key.Hash, key.FileIdx)); ok {
		head = entry.(sizeEntry).size
	}
	return size, tail || head > 0, full && head >= min(FileSize, size)
}
