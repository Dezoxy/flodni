package daemon

import (
	"context"
	"errors"
	"io"
	"sync"
	"syscall"
	"time"

	"flodni/internal/usenet"
	"flodni/internal/vfs"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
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
			child := &usenetVideo{lib: d.lib, file: file, ino: usenetFileIno(d.release.ID, name),
				path: usenetRootName + "/" + d.release.ID + "/" + name}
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
	path string // private path relative to the virtual mount
}

func (v *usenetVideo) attr() fuse.Attr {
	size := uint64(v.file.Size)
	// Match torrent files so importers can unlink a library symlink without
	// first trying to clear the read-only attribute on its target.
	return fuse.Attr{Ino: v.ino, Mode: syscall.S_IFREG | 0644, Nlink: 1, Size: size, Blocks: (size + 511) / 512}
}

func (v *usenetVideo) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Attr = v.attr()
	return 0
}

func (v *usenetVideo) Access(_ context.Context, mask uint32) syscall.Errno {
	if mask&(unix.W_OK|unix.X_OK) != 0 {
		return syscall.EACCES
	}
	return 0
}

func (v *usenetVideo) Setattr(context.Context, fs.FileHandle, *fuse.SetAttrIn, *fuse.AttrOut) syscall.Errno {
	return syscall.EROFS
}

// Demand reads stay concurrent. A hint requires two contiguous successful
// reads, and overlapping requests break the sequence. Only the newest request
// may establish a new baseline, regardless of completion order.
type usenetHandle struct {
	mu            sync.Mutex
	file          *usenet.File // Verified at open, cleared on release.
	closed        bool
	sequence      uint64
	inFlight      int
	lastEnd       int64
	hintCtx       context.Context
	cancelHint    context.CancelFunc
	releaseWarmup func()
	session       *usenetSession
}

type usenetReadSequence struct {
	file       *usenet.File // Keep in-flight reads independent of Release.
	id         uint64
	contiguous bool
	afterSeek  bool
}

var _ fs.FileReleaser = (*usenetHandle)(nil)

// resetHints is called with h.mu held. Hint contexts never have syscall parents.
func (h *usenetHandle) resetHints() {
	h.lastEnd = 0
	if h.cancelHint != nil {
		h.cancelHint()
		h.hintCtx, h.cancelHint = nil, nil
	}
}

func (h *usenetHandle) interruptSequence() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sequence++
	h.resetHints()
}

func (h *usenetHandle) Release(context.Context) syscall.Errno {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return 0
	}
	h.closed = true
	h.file = nil
	h.resetHints()
	releaseWarmup := h.releaseWarmup
	h.releaseWarmup = nil
	h.mu.Unlock()
	h.session.release()
	if releaseWarmup != nil {
		releaseWarmup()
	}
	return 0
}

func (v *usenetVideo) beginRead(ctx context.Context, h *usenetHandle, off int64, size int) (usenetReadSequence, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return usenetReadSequence{}, nil
	}
	previous := h.inFlight == 0 && h.lastEnd != 0
	contiguous := previous && h.lastEnd == off
	var release func()
	if !contiguous {
		if h.cancelHint != nil {
			// Retain a matching transfer before canceling the old generation.
			// This only updates provider bookkeeping. ReadAt still owns the I/O.
			release = v.lib.KeepPrefetchForRead(ctx, h.file, off, size)
		}
		h.resetHints()
	}
	h.inFlight++
	h.sequence++
	return usenetReadSequence{file: h.file, id: h.sequence, contiguous: contiguous, afterSeek: previous && !contiguous}, release
}

func (v *usenetVideo) finishRead(h *usenetHandle, read usenetReadSequence, end int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inFlight--
	if h.closed || read.id != h.sequence {
		return
	}
	if end == 0 || end >= v.file.Size {
		h.resetHints()
		return
	}
	h.lastEnd = end
	if !read.contiguous {
		return
	}
	if h.hintCtx == nil {
		h.hintCtx, h.cancelHint = context.WithCancel(context.Background())
	}
	// The library only schedules work here. Keep this ordered with the seek
	// handoff so cancellation cannot miss the hint while it is being registered.
	v.lib.PrefetchNextContext(h.hintCtx, read.file, end-1)
}

func (v *usenetVideo) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_ACCMODE|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if ctx.Err() != nil {
		return nil, 0, syscall.EINTR
	}
	release := v.lib.HoldWindowWarmup()
	file, err := v.lib.PreparePlayback(ctx, v.file)
	if err != nil {
		release()
		if ctx.Err() != nil {
			return nil, 0, syscall.EINTR
		}
		return nil, 0, syscall.EIO
	}
	return &usenetHandle{file: file, releaseWarmup: release, session: openUsenetSession(v.path, v.file.Size)}, 0, 0
}

func (v *usenetVideo) Read(ctx context.Context, handle fs.FileHandle, dest []byte, off int64) (result fuse.ReadResult, errno syscall.Errno) {
	h, _ := handle.(*usenetHandle)
	if off < 0 || off >= v.file.Size {
		if h != nil {
			h.interruptSequence()
		}
		if off < 0 {
			return nil, syscall.EINVAL
		}
		return fuse.ReadResultData(nil), 0
	}
	if len(dest) == 0 {
		return fuse.ReadResultData(nil), 0
	}
	dest = dest[:min(int64(len(dest)), v.file.Size-off)]
	started := time.Now()
	var session *usenetSession
	if h != nil {
		session = h.session
	}
	fuseReadsInFlight.Store(&started, session)
	defer fuseReadsInFlight.Delete(&started)
	ctx, cancel := context.WithTimeout(ctx, fusePlaybackReadBudget)
	defer cancel()
	var end int64
	file := v.file
	if h != nil {
		read, release := v.beginRead(ctx, h, off, len(dest))
		if read.id != 0 {
			file = read.file
			defer func() {
				h.session.record(started, off, end, read.afterSeek, errno)
				v.finishRead(h, read, end)
			}()
		}
		if release != nil {
			defer release()
		}
	}
	n, sources, err := v.lib.ReadAtWithSources(ctx, file, dest, off)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return nil, syscall.EINTR
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		fuseReadTimeouts.Add(1)
		usenetQuality.timeout.Add(1)
		countUsenetPlaybackFailure(err)
		return nil, syscall.ETIMEDOUT
	case n != len(dest) || (err != nil && err != io.EOF):
		usenetQuality.eio.Add(1)
		countUsenetPlaybackFailure(err)
		return nil, syscall.EIO
	}
	end = off + int64(n)
	deliveredUsenet.ram.Add(sources.RAMBytes)
	deliveredUsenet.disk.Add(sources.DiskBytes)
	deliveredUsenet.network.Add(sources.NetworkBytes)
	deliveredUsenet.unknown.Add(sources.UnknownBytes)
	return fuse.ReadResultData(dest[:n]), 0
}
