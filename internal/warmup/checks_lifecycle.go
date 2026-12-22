package warmup

import (
	"os"
	"path/filepath"
	"strings"
)

// Keep managing companions after an opt-out. The legacy engine can share
// its directory with unrelated files, so only an explicit index owns them.
func (d *DiskWarmupCache) managedChecks(name string) bool {
	if d.indexDir == "" || d.indexDir != d.dir {
		return false
	}
	window, ok := strings.CutSuffix(name, checksSuffix)
	if !ok {
		return false
	}
	stem, ok := strings.CutSuffix(window, warmupSuffix)
	if !ok {
		stem, ok = strings.CutSuffix(window, tailSuffix)
		if !ok {
			return false
		}
	}
	key := splitCacheName(stem)
	return key.FileIdx > 0 && catchupVictimKey(stem, key)
}

// removeChecksAt only removes a regular companion after its window is gone.
// The caller holds tailMu and debits only on success. A changed directory,
// replacement window or failed stat cannot authorize an unlink.
func (d *DiskWarmupCache) removeChecksAt(root *os.Root, name string) bool {
	if !d.managedChecks(name) {
		return false
	}
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !singleCheckFile(info) {
		return false
	}
	if _, err := root.Lstat(strings.TrimSuffix(name, checksSuffix)); !os.IsNotExist(err) {
		return false
	}
	return removalSucceeded(name, root.Remove(name))
}

// dropChecks follows a successful single-window removal under tailMu.
func (d *DiskWarmupCache) dropChecks(path string) {
	delete(d.fragments, path)
	checks := path + checksSuffix
	if _, tracked := d.ledger[checks]; !tracked && !d.verifyBlocks {
		return
	}
	name, err := cacheLeaf(d.dir, checks)
	if err != nil || !d.managedChecks(name) || (d.allocation != nil && !d.allocation.Snapshot().Available) {
		return
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return
	}
	defer release()
	if d.removeChecksAt(root, name) {
		d.debit(checks)
	}
}

// Use the startup directory listing after residue and tail cleanup, regardless
// of entry order. Never read or parse verification data during the walk.
func (d *DiskWarmupCache) scanChecks(root *os.Root, entries []os.DirEntry, allowCleanup bool) int64 {
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if !d.managedChecks(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if allowCleanup && singleCheckFile(info) {
			window := strings.TrimSuffix(name, checksSuffix)
			if _, err := root.Lstat(window); os.IsNotExist(err) && removalSucceeded(name, root.Remove(name)) {
				continue
			}
		}
		total += d.scanned(filepath.Join(d.dir, name), info)
	}
	return total
}
