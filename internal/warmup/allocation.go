package warmup

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	allocationCheckpoint  = 64 << 20
	allocationPlanSpace   = 256 << 20
	allocationSlack       = 512 << 20
	allocationMetadata    = 8 << 10
	allocationSyncAt      = 64 << 20
	allocationCoverageMax = 1 << 20
)

var errAllocationMount = errors.New("dedicated ext4 cache mount unavailable")

// AllocationSnapshot reports filesystem use and guard reservations. Available
// describes mount verification, independently of remaining write capacity.
type AllocationSnapshot struct {
	Enabled, Available                   bool
	LimitBytes, UsedBytes, ReservedBytes int64
	Refusals                             uint64
}

type allocationStats struct {
	used, available, block int64
}

// AllocationGuard admits peak disk growth before cache writers allocate. It
// does not perform I/O on playback cache reads. A non-nil unverified guard
// declines all cache writes.
type AllocationGuard struct {
	mu       sync.Mutex
	sample   func() (allocationStats, error)
	syncDisk func() error
	dir      *os.File
	root     *os.Root
	limit    int64
	active   int64
	pending  int64
	refusals uint64
	syncDone chan struct{}
	nextSync time.Time
	closed   bool
}

// OpenAllocationGuard verifies an existing cache index in a separate ext4
// mount. A zero quota leaves legacy write behaviour enabled.
func OpenAllocationGuard(indexDir string, quotaGiB int64) *AllocationGuard {
	if quotaGiB == 0 {
		return nil
	}
	g := &AllocationGuard{}
	if quotaGiB < 0 || quotaGiB > math.MaxInt64>>30 {
		return g
	}
	g.limit = quotaGiB << 30
	if !filepath.IsAbs(indexDir) || filepath.Clean(indexDir) != indexDir {
		return g
	}
	mount := filepath.Dir(indexDir)
	if mount == "/" {
		return g
	}
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW
	boundary, err := os.OpenFile(mount, flags, 0)
	if err != nil {
		return g
	}
	defer func() { _ = boundary.Close() }()
	var m, p unix.Stat_t
	if unix.Fstat(int(boundary.Fd()), &m) != nil || unix.Stat(filepath.Dir(mount), &p) != nil || m.Dev == p.Dev {
		return g
	}
	mountID := ext4MountID(int(boundary.Fd()))
	if mountID == 0 {
		return g
	}
	fd, err := unix.Openat(int(boundary.Fd()), filepath.Base(indexDir), flags|unix.O_CLOEXEC, 0)
	if err != nil {
		return g
	}
	dir := os.NewFile(uintptr(fd), indexDir)
	orig, err := dir.Stat()
	var dev unix.Stat_t
	if err != nil || unix.Fstat(fd, &dev) != nil || dev.Dev != m.Dev || allocationMountID(fd) != mountID {
		_ = dir.Close()
		return g
	}
	root, err := os.OpenRoot(indexDir)
	if err != nil {
		_ = dir.Close()
		return g
	}
	if item, err := root.Stat("."); err != nil || !os.SameFile(orig, item) {
		_ = root.Close()
		_ = dir.Close()
		return g
	}
	sample := func() (allocationStats, error) {
		item, err := os.Lstat(indexDir)
		if err != nil || !os.SameFile(orig, item) {
			return allocationStats{}, errAllocationMount
		}
		var fs unix.Statfs_t
		if err := unix.Fstatfs(fd, &fs); err != nil || fs.Type != unix.EXT4_SUPER_MAGIC ||
			fs.Frsize <= 0 || fs.Bfree > fs.Blocks || fs.Bavail > fs.Bfree {
			return allocationStats{}, errAllocationMount
		}
		block, used := uint64(fs.Frsize), fs.Blocks-fs.Bfree
		if block > 1<<20 || used > math.MaxInt64/block || fs.Bavail > math.MaxInt64/block {
			return allocationStats{}, errAllocationMount
		}
		return allocationStats{int64(used * block), int64(fs.Bavail * block), int64(block)}, nil
	}
	if _, err := sample(); err != nil {
		_ = root.Close()
		_ = dir.Close()
		return g
	}
	g.dir, g.root, g.sample = dir, root, sample
	g.syncDisk = func() error { return unix.Syncfs(fd) }
	return g
}

// Distinguish ext4 from ext2/ext3, which share the same statfs magic.
func ext4MountID(fd int) uint64 {
	id := allocationMountID(fd)
	if id == 0 {
		return 0
	}
	info, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return 0
	}
	defer func() { _ = info.Close() }()
	return findExt4Mount(info, id)
}

func allocationMountID(fd int) uint64 {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err != nil ||
		st.Mask&unix.STATX_MNT_ID == 0 {
		return 0
	}
	return st.Mnt_id
}

func findExt4Mount(info io.Reader, id uint64) uint64 {
	want := strconv.FormatUint(id, 10)
	scan := bufio.NewScanner(info)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		head, rest, found := strings.Cut(scan.Text(), " - ")
		mount, _, valid := strings.Cut(head, " ")
		kind, _, known := strings.Cut(rest, " ")
		if found && valid && known && mount == want && kind == "ext4" {
			return id
		}
	}
	return 0
}

// ReservePlan reserves worst-case bytes for a plan write and its staging.
// A verified, fsynced or unallocated permit returns with settled=true. Release
// only after closing file handles and cleaning up temporary allocations.
func (g *AllocationGuard) ReservePlan(bytes int64) (finish func(settled bool), ok bool) {
	return g.reserve(bytes, false)
}

// CanPrepare reports whether one plan could presently be admitted.
func (g *AllocationGuard) CanPrepare() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.check(16<<10, false)
	if !ok {
		g.kickSync()
	}
	return ok
}

func (g *AllocationGuard) canFitMedia(bytes int64) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.check(bytes, true)
	if !ok {
		g.kickSync()
	}
	return ok
}

// fillAllocationPeak covers final windows and the coverage sidecar. A rolling
// fill also holds a scratch copy of both windows and one staged replacement.
func fillAllocationPeak(head, tail int64, holdWindows, rolling bool) int64 {
	// Production windows are small, but a malformed config must not wrap.
	const overhead = allocationCoverageMax + 8*allocationMetadata + 8*tailPage
	if head < 0 || tail < 0 || head > (math.MaxInt64-overhead)/6 || tail > (math.MaxInt64-overhead)/6 {
		return -1
	}
	switch {
	case rolling:
		return 2*(head+tail) + max(head, tail) + overhead
	case holdWindows:
		return head + tail + overhead
	default:
		return max(head, tail) + overhead
	}
}

func (g *AllocationGuard) reserveMedia(bytes int64, held bool) (func(bool), bool) {
	if held {
		return func(bool) {}, true
	}
	return g.reserve(bytes, true)
}

func (g *AllocationGuard) reserve(bytes int64, media bool) (func(bool), bool) {
	if g == nil {
		return func(bool) {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	charge, ok := g.check(bytes, media)
	if !ok {
		g.refusals++
		g.kickSync()
		return nil, false
	}
	g.active += charge
	done := false
	return func(settled bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if done {
			return
		}
		done = true
		g.active -= charge
		if !settled {
			g.pending += charge
		}
		if g.pending >= allocationSyncAt {
			g.kickSync()
		}
	}, true
}

func (g *AllocationGuard) check(bytes int64, media bool) (int64, bool) {
	if g.closed || g.sample == nil || bytes < 0 {
		return 0, false
	}
	st, err := g.sample()
	if err != nil || st.block <= 0 || st.block > 1<<20 || st.used < 0 || st.available < 0 {
		return 0, false
	}
	metadata := max(allocationMetadata, 2*st.block)
	if bytes > math.MaxInt64-(st.block-1)-metadata {
		return 0, false
	}
	charge := ((bytes+st.block-1)/st.block)*st.block + metadata
	ceiling := g.limit - allocationCheckpoint - allocationSlack
	if media {
		ceiling -= allocationPlanSpace
	}
	reserved := g.active + g.pending
	return charge, ceiling >= st.used && reserved <= ceiling-st.used &&
		charge <= ceiling-st.used-reserved && reserved <= st.available && charge <= st.available-reserved
}

// kickSync reconciles an epoch of delayed allocations without holding cache
// locks. New reservations keep accounting for that epoch until ext4 flushes it.
func (g *AllocationGuard) kickSync() {
	if g.closed || g.active != 0 || g.pending == 0 || g.syncDone != nil || g.syncDisk == nil || time.Now().Before(g.nextSync) {
		return
	}
	done := make(chan struct{})
	g.syncDone = done
	pending := g.pending
	go func() {
		err := g.syncDisk()
		g.mu.Lock()
		defer g.mu.Unlock()
		if err == nil {
			g.pending -= pending
			g.nextSync = time.Time{}
		} else {
			g.nextSync = time.Now().Add(time.Second)
		}
		g.syncDone = nil
		close(done)
	}()
}

func (g *AllocationGuard) Snapshot() AllocationSnapshot {
	if g == nil {
		return AllocationSnapshot{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	result := AllocationSnapshot{
		Enabled: true, LimitBytes: g.limit,
		ReservedBytes: g.active + g.pending + allocationCheckpoint + allocationSlack,
		Refusals:      g.refusals,
	}
	if !g.closed && g.sample != nil {
		st, err := g.sample()
		result.Available, result.UsedBytes = err == nil, st.used
	}
	return result
}

// MatchesIndex checks the identity of an opened index directory before a
// separate writer pins that directory. The opt-out leaves existing behavior.
func (g *AllocationGuard) MatchesIndex(candidate os.FileInfo) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.dir == nil || candidate == nil {
		return false
	}
	info, err := g.dir.Stat()
	return err == nil && os.SameFile(info, candidate)
}

// Close marks the guard unavailable and waits for an active filesystem sample
// reconciliation before releasing the pinned directory.
func (g *AllocationGuard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	done := g.syncDone
	g.mu.Unlock()
	if done != nil {
		<-done
	}
	if g.root == nil {
		return nil
	}
	return errors.Join(g.root.Close(), g.dir.Close())
}

func (g *AllocationGuard) open(path string, flags int, perm os.FileMode) (*os.File, error) {
	if g == nil {
		return os.OpenFile(path, flags, perm)
	}
	if g.root == nil {
		return nil, errAllocationMount
	}
	return g.root.OpenFile(filepath.Base(path), flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, perm)
}

func (g *AllocationGuard) createStage(dir string) (*os.File, error) {
	if g == nil {
		return os.CreateTemp(dir, fillStagePrefix+"*")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	name := filepath.Join(dir, fillStagePrefix+hex.EncodeToString(id[:]))
	return g.open(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
}

func (g *AllocationGuard) remove(path string) error {
	if g == nil {
		return os.Remove(path)
	}
	if g.root == nil {
		return errAllocationMount
	}
	return g.root.Remove(filepath.Base(path))
}

func (g *AllocationGuard) rename(oldPath, newPath string) error {
	if g == nil {
		return os.Rename(oldPath, newPath)
	}
	if g.root == nil {
		return errAllocationMount
	}
	return g.root.Rename(filepath.Base(oldPath), filepath.Base(newPath))
}

func (d *DiskWarmupCache) writeDenseMarker(path string) {
	if d.allocation == nil {
		writeMarker(path)
		return
	}
	finish, ok := d.allocation.reserve(0, true)
	if !ok {
		return
	}
	f, err := d.allocation.open(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err == nil {
		_ = f.Close()
	}
	finish(err != nil)
}

func (d *DiskWarmupCache) openWindow(path string, held bool) (*os.File, error) {
	if d.allocation == nil {
		return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	}
	finish, ok := d.allocation.reserveMedia(0, held)
	if !ok {
		return nil, ErrNoRoom
	}
	f, err := d.allocation.open(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0644)
	finish(err != nil)
	return f, err
}

func (g *AllocationGuard) truncate(path string, length int64) error {
	if g == nil {
		return os.Truncate(path, length)
	}
	f, err := g.open(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if length > info.Size() {
		return ErrNoRoom // corruption handling may only shrink a file
	}
	return f.Truncate(length)
}
