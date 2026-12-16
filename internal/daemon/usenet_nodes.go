package daemon

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/usenet"
	"flodni/internal/vfs"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

const usenetRootName = "usenet"

// The catalog and each release are read-only snapshots. No node needs a
// physical stub, a torrent map entry, or a call to the provider to list it.
type usenetDir struct {
	fs.Inode
	lib     *usenet.Library
	release *usenet.Release // nil at the top
}

func usenetDirIno(id string) uint64 {
	return vfs.GenerateDirInode("usenet\x00" + id)
}

func usenetFileIno(id, name string) uint64 {
	return hashFilenameToInode("usenet\x00"+id+"\x00"+name) & vfs.InodeFileMask
}

func (d *usenetDir) attr() fuse.Attr {
	var id string
	if d.release != nil {
		id = d.release.ID
	}
	return fuse.Attr{Ino: usenetDirIno(id), Mode: syscall.S_IFDIR | 0555, Nlink: 2, Size: 4096}
}

func (d *usenetDir) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Attr = d.attr()
	return 0
}

func (d *usenetDir) attach(ctx context.Context, parent *fs.Inode, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	out.Attr = d.attr()
	return parent.NewInode(ctx, d, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: out.Ino, Gen: 1}), 0
}

func (d *usenetDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if d.release == nil {
		release := d.lib.Get(name)
		if release == nil {
			return nil, syscall.ENOENT
		}
		child := &usenetDir{lib: d.lib, release: release}
		return child.attach(ctx, &d.Inode, out)
	}
	for _, file := range d.release.Files {
		if file.Name == name {
			child := &usenetVideo{lib: d.lib, file: file, ino: usenetFileIno(d.release.ID, name)}
			out.Attr = child.attr()
			return d.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG, Ino: out.Ino, Gen: 1}), 0
		}
	}
	return nil, syscall.ENOENT
}

func (d *usenetDir) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	var entries []fuse.DirEntry
	if d.release == nil {
		releases := d.lib.List()
		entries = make([]fuse.DirEntry, len(releases))
		for i, r := range releases {
			entries[i] = fuse.DirEntry{Name: r.ID, Mode: syscall.S_IFDIR, Ino: usenetDirIno(r.ID), Off: uint64(i + 1)}
		}
	} else {
		entries = make([]fuse.DirEntry, len(d.release.Files))
		for i, f := range d.release.Files {
			entries[i] = fuse.DirEntry{Name: f.Name, Mode: syscall.S_IFREG, Ino: usenetFileIno(d.release.ID, f.Name), Off: uint64(i + 1)}
		}
	}
	return &nfsDirStream{entries: entries}, 0
}

// go-fuse defaults to successful removals. Reserve the synthetic directory
// while preserving the bridge's existing behavior for other root entries.
func (r *VirtualMkvRoot) Rmdir(_ context.Context, name string) syscall.Errno {
	if r.reservesUsenet() && name == usenetRootName {
		return syscall.EROFS
	}
	return 0
}

func (d *usenetDir) Rmdir(context.Context, string) syscall.Errno  { return syscall.EROFS }
func (d *usenetDir) Unlink(context.Context, string) syscall.Errno { return syscall.EROFS }

type usenetVideo struct {
	fs.Inode
	lib  *usenet.Library
	file *usenet.File
	ino  uint64
}

func (v *usenetVideo) attr() fuse.Attr {
	size := uint64(v.file.Size)
	return fuse.Attr{Ino: v.ino, Mode: syscall.S_IFREG | 0444, Nlink: 1, Size: size, Blocks: (size + 511) / 512}
}

func (v *usenetVideo) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Attr = v.attr()
	return 0
}

// FUSE can complete several reads on the same handle concurrently. Only
// adjacent completions on that open are evidence of sequential playback.
type usenetHandle struct {
	lastEnd       atomic.Int64 // exclusive, zero until the first successful read
	releaseWarmup func()
}

var _ fs.FileReleaser = (*usenetHandle)(nil)

func (h *usenetHandle) Release(context.Context) syscall.Errno {
	if h.releaseWarmup != nil {
		h.releaseWarmup()
	}
	return 0
}

func (v *usenetVideo) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_ACCMODE|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if ctx.Err() != nil {
		return nil, 0, syscall.EINTR
	}
	return &usenetHandle{releaseWarmup: v.lib.HoldWindowWarmup()}, 0, 0
}

func (v *usenetVideo) Read(ctx context.Context, handle fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if off < 0 {
		return nil, syscall.EINVAL
	}
	if off >= v.file.Size || len(dest) == 0 {
		return fuse.ReadResultData(nil), 0
	}
	dest = dest[:min(int64(len(dest)), v.file.Size-off)]
	started := time.Now()
	fuseReadsInFlight.Store(&started, struct{}{})
	defer fuseReadsInFlight.Delete(&started)
	ctx, cancel := context.WithTimeout(ctx, fusePlaybackReadBudget)
	defer cancel()
	n, err := v.lib.ReadAt(ctx, v.file, dest, off)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return nil, syscall.EINTR
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		fuseReadTimeouts.Add(1)
		return nil, syscall.ETIMEDOUT
	case n != len(dest) || (err != nil && err != io.EOF):
		return nil, syscall.EIO
	}
	if h, ok := handle.(*usenetHandle); ok && h != nil {
		end := off + int64(n)
		if previous := h.lastEnd.Swap(end); previous != 0 && previous == off && end < v.file.Size {
			v.lib.PrefetchNext(v.file, end-1)
		}
	}
	return fuse.ReadResultData(dest[:n]), 0
}
