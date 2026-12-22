package warmup

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// InspectFileEviction reports the allocated bytes in an exact file's windows.
// EvictFile repeats the same protection and disk checks under the write locks.
func (d *DiskWarmupCache) InspectFileEviction(key FileKey, filling func(FileKey) bool) (int64, string) {
	return d.fileEviction(key, false, filling)
}

func (d *DiskWarmupCache) EvictFile(key FileKey, filling func(FileKey) bool) (int64, string) {
	return d.fileEviction(key, true, filling)
}

func (d *DiskWarmupCache) fileEviction(key FileKey, execute bool, filling func(FileKey) bool) (int64, string) {
	if d == nil {
		return 0, "cache_unavailable"
	}
	hash, err := hex.DecodeString(key.Hash)
	if err != nil || len(hash) != 20 || hex.EncodeToString(hash) != key.Hash || key.FileIdx <= 0 {
		return 0, "invalid_cache_key"
	}
	d.mu.Lock()
	d.tailMu.Lock()
	evictionProtectionMu.Lock()
	e, count, reason := d.fileEvictionLocked(key, execute, filling)
	evictionProtectionMu.Unlock()
	d.tailMu.Unlock()
	d.mu.Unlock()
	if execute && count > 0 {
		reportEvictions([]Eviction{e})
	}
	return e.HeadBytes + e.TailBytes, reason
}

func (d *DiskWarmupCache) fileEvictionLocked(key FileKey, execute bool, filling func(FileKey) bool) (e Eviction, count int, reason string) {
	e = Eviction{Key: key, Trigger: TriggerRequest}
	head := d.filePath(key.Hash, key.FileIdx)
	tail := d.tailPath(key.Hash, key.FileIdx)
	if IsOpen == nil || IsPlayed == nil {
		return e, 0, "protection_unavailable"
	}
	if IsOpen(key) || IsPlayed(key) || (filling != nil && filling(key)) {
		return e, 0, "file_protected"
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return e, 0, "cache_unavailable"
	}
	defer release()
	paths := [2]string{head, tail}
	var info, checks [2]os.FileInfo
	for i, path := range paths {
		entry, err := root.Lstat(filepath.Base(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !entry.Mode().IsRegular() {
			return e, 0, "cache_window_unavailable"
		}
		info[i] = entry
		name := filepath.Base(path) + checksSuffix
		if !d.managedChecks(name) {
			continue
		}
		entry, err = root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !singleCheckFile(entry) {
			return e, 0, "cache_window_unavailable"
		}
		checks[i] = entry
	}
	if info[0] == nil && info[1] == nil {
		return e, 0, "cache_window_missing"
	}
	if (checks[0] != nil || checks[1] != nil) && d.allocation != nil && !d.allocation.Snapshot().Available {
		return e, 0, "cache_unavailable"
	}
	if execute {
		d.removals.Add(1)
	}
	for i, path := range paths {
		if info[i] == nil {
			continue
		}
		if execute {
			d.closeHandle(path)
			name := filepath.Base(path)
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				logf.Warn("cache window eviction failed", "file", name, "err", err)
				reason = "cache_window_remove_failed"
				continue
			}
			if err := root.Remove(name + coverSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
				logf.Warn("cache coverage eviction failed", "file", name, "err", err)
			}
			d.sizeCache.Delete(path)
			d.tailCoverage.Delete(path)
			d.debit(path)
			count++
		}
		bytes := allocatedBytes(info[i])
		if checks[i] != nil {
			if !execute || d.removeChecksAt(root, filepath.Base(path)+checksSuffix) {
				bytes += allocatedBytes(checks[i])
				if execute {
					d.debit(path + checksSuffix)
				}
			} else {
				reason = "cache_window_remove_failed"
			}
		}
		if i == 0 {
			e.HeadBytes = bytes
			if execute {
				evictedHeads.Add(1)
				evictedHeadBytes.Add(bytes)
			}
		} else {
			e.TailBytes = bytes
			if execute {
				evictedTails.Add(1)
				evictedTailBytes.Add(bytes)
			}
		}
		if age := time.Since(info[i].ModTime()); e.Age == 0 || age < e.Age {
			e.Age = age
		}
	}
	if execute && reason == "" {
		d.lastRead.Delete(key)
	}
	return e, count, reason
}
