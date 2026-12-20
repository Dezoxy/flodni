package warmup

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// FilesystemStats describes the physical filesystem containing the pinned
// index. These are observations only, independent of cache admission.
type FilesystemStats struct {
	CapacityBytes, AvailableBytes, FreeBytes int64
}

func indexDescriptorName(fd int) string {
	name, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return ""
	}
	return name
}

// ObserveFilesystem samples only the descriptor pinned by a verified guard.
// Never resolve the configured path again: it may now point into a FUSE
// mount. A slow sample holds neither the guard lock nor a writer permit.
func (g *AllocationGuard) ObserveFilesystem() (FilesystemStats, bool) {
	if g == nil || !g.mu.TryLock() {
		return FilesystemStats{}, false
	}
	if g.closed || g.sample == nil || g.dir == nil || g.indexMount == 0 || g.indexFDName == "" {
		g.mu.Unlock()
		return FilesystemStats{}, false
	}
	fd, err := unix.FcntlInt(g.dir.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	name, mount := g.indexFDName, g.indexMount
	g.mu.Unlock()
	if err != nil {
		return FilesystemStats{}, false
	}
	defer func() { _ = unix.Close(fd) }()

	// Reject renamed or removed directories and detached mounts. readlink
	// reads the kernel's descriptor name without following it.
	if indexDescriptorName(fd) != name || ext4MountID(fd) != mount {
		return FilesystemStats{}, false
	}
	var fs unix.Statfs_t
	if unix.Fstatfs(fd, &fs) != nil || !g.mu.TryLock() {
		return FilesystemStats{}, false
	}
	defer g.mu.Unlock()
	if g.closed {
		return FilesystemStats{}, false
	}
	return filesystemBytes(fs)
}

func filesystemBytes(fs unix.Statfs_t) (FilesystemStats, bool) {
	const maxExact = 1<<53 - 1
	if fs.Type != unix.EXT4_SUPER_MAGIC || fs.Frsize <= 0 || fs.Frsize > 1<<20 ||
		fs.Blocks == 0 || fs.Bfree > fs.Blocks || fs.Bavail > fs.Bfree ||
		fs.Blocks > maxExact/uint64(fs.Frsize) {
		return FilesystemStats{}, false
	}
	unit := int64(fs.Frsize)
	return FilesystemStats{
		CapacityBytes:  int64(fs.Blocks) * unit,
		AvailableBytes: int64(fs.Bavail) * unit,
		FreeBytes:      int64(fs.Bfree) * unit,
	}, true
}
