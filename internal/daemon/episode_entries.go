package daemon

import (
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
)

type episodeEntries struct {
	source string
	log    *slog.Logger
	root   atomic.Pointer[fs.Inode]
}

// notify runs only after a library add has released its locks. Never call
// NotifyEntry from FUSE itself or while holding locks its requests can need.
func (e *episodeEntries) notify(paths []string) {
	root := e.root.Load()
	if root == nil {
		return
	}
	type entry struct {
		parent *fs.Inode
		name   string
	}
	seen := make(map[entry]bool)
	failed := 0
	for _, path := range paths {
		parent, name := e.target(root, path)
		if parent == nil || seen[entry{parent, name}] {
			continue
		}
		seen[entry{parent, name}] = true
		// ENOENT is normal when the kernel has no cached name.
		if errno := parent.NotifyEntry(name); errno != 0 && errno != syscall.ENOENT {
			failed++
		}
	}
	if failed > 0 {
		e.log.Warn("FUSE episode entry invalidation failed, cached names may persist until expiry", "failed", failed)
	}
}

// Walk the mounted tree only. A negative lookup has no child inode, so
// refresh the first missing component even when it is a directory.
func (e *episodeEntries) target(root *fs.Inode, path string) (*fs.Inode, string) {
	if path != filepath.Clean(path) || strings.ContainsRune(path, 0) || !strings.EqualFold(filepath.Ext(path), ".mkv") {
		return nil, ""
	}
	rel, err := filepath.Rel(e.source, path)
	if err != nil || !strings.HasPrefix(rel, "tv/") {
		return nil, ""
	}
	parent := root
	for {
		name, rest, more := strings.Cut(rel, "/")
		if !more {
			return parent, name
		}
		child := parent.GetChild(name)
		if child == nil {
			return parent, name
		}
		if !child.IsDir() {
			return nil, ""
		}
		parent, rel = child, rest
	}
}
