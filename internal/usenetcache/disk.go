package usenetcache

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const (
	maxEntries   = 16 << 10
	maxInventory = 2 * maxEntries
	maxStages    = 8
	stagePrefix  = ".stage-"
	statMask     = unix.STATX_BASIC_STATS | unix.STATX_MNT_ID
	dirFlags     = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
)

type entry struct {
	stat          unix.Statx_t
	offset, bytes int64
	length        int64
}

type hotRecord struct {
	key  [32]byte
	stat unix.Statx_t
	record
}

type diskStore struct {
	index, dir         *os.File
	indexPath          string
	indexStat, dirStat unix.Statx_t
	guard              allocationGuard
	limit              atomic.Int64
	block, used        int64
	entries            map[[32]byte]entry
	hot                [2]hotRecord
	owner              *Store
	writeBlocked       bool
}

func openDisk(indexPath string, limit int64, guard allocationGuard, owner *Store) (*diskStore, error) {
	if !filepath.IsAbs(indexPath) || indexPath != filepath.Clean(indexPath) || limit <= 0 {
		return nil, errUnavailable
	}
	index, err := openFileAt(unix.AT_FDCWD, indexPath, dirFlags, 0, unix.RESOLVE_NO_SYMLINKS)
	if err != nil {
		return nil, errUnavailable
	}
	d := &diskStore{index: index, indexPath: indexPath, guard: guard,
		owner: owner, entries: make(map[[32]byte]entry)}
	d.limit.Store(limit)
	if err := d.open(); err != nil {
		_ = d.close()
		return nil, err
	}
	return d, nil
}

func (d *diskStore) open() error {
	if !d.guard.MatchesUsenetIndex(d.index) {
		return errUnavailable
	}
	fd := int(d.index.Fd())
	var ok bool
	d.indexStat, ok = statAt(fd, "", unix.AT_EMPTY_PATH)
	if !ok {
		return errUnavailable
	}
	dir, err := openChild(fd, directoryName, dirFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		finish, reserved := d.guard.ReserveUsenetMedia(0)
		if !reserved {
			return errUnavailable
		}
		if err = unix.Mkdirat(fd, directoryName, 0700); err == nil {
			err = d.index.Sync()
			finish(err == nil)
		} else {
			finish(true)
		}
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return errUnavailable
		}
		dir, err = openChild(fd, directoryName, dirFlags, 0)
	}
	if err != nil {
		return errUnavailable
	}
	d.dir = dir
	leaf := int(dir.Fd())
	d.dirStat, ok = statAt(leaf, "", unix.AT_EMPTY_PATH)
	if !ok || d.dirStat.Mode != unix.S_IFDIR|0700 || d.dirStat.Uid != uint32(os.Geteuid()) ||
		d.dirStat.Mnt_id != d.indexStat.Mnt_id || !d.attached() {
		return errUnavailable
	}
	if err := unix.Flock(leaf, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return errBusy
		}
		return errUnavailable
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(leaf, &fs); err != nil || fs.Frsize < 512 || fs.Frsize > 1<<20 {
		return errUnavailable
	}
	d.block = fs.Frsize
	return d.inventory()
}

func openFileAt(fd int, path string, flags, mode int, resolve uint64) (*os.File, error) {
	file, err := unix.Openat2(fd, path, &unix.OpenHow{Flags: uint64(flags), Mode: uint64(mode), Resolve: resolve})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(file), "Usenet edge cache"), nil
}

func openChild(fd int, name string, flags, mode int) (*os.File, error) {
	return openFileAt(fd, name, flags, mode, unix.RESOLVE_BENEATH|unix.RESOLVE_NO_SYMLINKS|unix.RESOLVE_NO_XDEV)
}

func statAt(fd int, path string, flags int) (st unix.Statx_t, ok bool) {
	err := unix.Statx(fd, path, flags|unix.AT_SYMLINK_NOFOLLOW, statMask, &st)
	return st, err == nil && st.Mask&statMask == statMask && st.Mnt_id != 0
}

func sameInode(a, b unix.Statx_t) bool {
	return a.Mnt_id == b.Mnt_id && a.Ino == b.Ino && a.Dev_major == b.Dev_major && a.Dev_minor == b.Dev_minor
}

func sameRecord(a, b unix.Statx_t) bool {
	return sameInode(a, b) && a.Mode == b.Mode && a.Uid == b.Uid && a.Nlink == b.Nlink &&
		a.Size == b.Size && a.Blocks == b.Blocks && a.Ctime == b.Ctime && a.Mtime == b.Mtime
}

func (d *diskStore) attached() bool {
	index, ok := statAt(unix.AT_FDCWD, d.indexPath, 0)
	if !ok || !sameInode(index, d.indexStat) {
		return false
	}
	dir, ok := statAt(int(d.index.Fd()), directoryName, 0)
	return ok && sameInode(dir, d.dirStat) && dir.Mode == d.dirStat.Mode && dir.Uid == d.dirStat.Uid
}

func (d *diskStore) readFile(name string) (*os.File, unix.Statx_t, bool) {
	fd := int(d.dir.Fd())
	expected, ok := statAt(fd, name, 0)
	if !ok || !d.privateRecord(expected) {
		return nil, unix.Statx_t{}, false
	}
	file, err := openChild(fd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, unix.Statx_t{}, false
	}
	st, ok := statAt(int(file.Fd()), "", unix.AT_EMPTY_PATH)
	if !ok || !sameRecord(expected, st) {
		_ = file.Close()
		return nil, unix.Statx_t{}, false
	}
	return file, st, true
}

func (d *diskStore) privateRecord(st unix.Statx_t) bool {
	return st.Mnt_id == d.dirStat.Mnt_id && st.Mode == unix.S_IFREG|0600 &&
		st.Nlink == 1 && st.Uid == d.dirStat.Uid
}

func (d *diskStore) inventory() error {
	names, err := d.dir.Readdirnames(maxInventory + 1)
	if err != nil && !errors.Is(err, io.EOF) || len(names) > maxInventory {
		return errUnavailable
	}
	// A single worker can leave one stage after an interruption. Bound the
	// work even when someone has populated the directory independently.
	stages := 0
	for _, name := range names {
		if strings.HasPrefix(name, stagePrefix) {
			stages++
			if stages > maxStages {
				return errUnavailable
			}
		}
	}
	sort.Strings(names)
	for _, name := range names {
		leaf, staging := strings.CutPrefix(name, stagePrefix)
		key, known := parseName(leaf)
		if !known {
			continue
		}
		file, st, ok := d.readFile(name)
		if !ok {
			continue
		}
		if staging {
			_, valid := readRecord(file, key, st.Size)
			_ = file.Close()
			if valid {
				if !d.reapStage(name, st) {
					return errUnavailable
				}
			} else if !d.chargeExisting(st) {
				return errUnavailable
			}
			continue
		}
		var h header
		_, readErr := io.ReadFull(file, h[:])
		_ = file.Close()
		if !d.chargeExisting(st) {
			return errUnavailable
		}
		offset, length, valid := h.recordRange(st.Size)
		if readErr != nil || !valid {
			d.owner.corrupt.Add(1)
			continue
		}
		d.entries[key] = entry{stat: st, offset: offset, length: int64(length), bytes: int64(st.Blocks) * 512}
	}
	// Reopening at a lower quota preserves verified records. Only a
	// subsequent admitted write or explicit reclaim may evict them.
	return nil
}

// Include private regular files in the reserved cache namespace in the
// physical quota even when damage prevents identifying them for deletion.
func (d *diskStore) chargeExisting(st unix.Statx_t) bool {
	if st.Blocks > uint64((math.MaxInt64-d.used)/512) {
		return false
	}
	d.addUsed(int64(st.Blocks) * 512)
	return true
}

func (d *diskStore) reapStage(name string, st unix.Statx_t) bool {
	finish, ok := d.guard.ReserveUsenetMedia(0)
	if !ok {
		return false
	}
	removed := d.unlink(name, st)
	err := d.dir.Sync()
	finish(err == nil)
	return removed && err == nil
}

func (d *diskStore) load(key [32]byte) (record, bool) {
	if !d.attached() {
		return record{}, false
	}
	current, ok := d.entries[key]
	if !ok {
		return record{}, false
	}
	name := entryName(key)
	st, ok := statAt(int(d.dir.Fd()), name, 0)
	if !ok || !sameRecord(st, current.stat) {
		d.owner.corrupt.Add(1)
		return record{}, false
	}
	for i, hot := range d.hot {
		if hot.data != nil && hot.key == key && sameRecord(hot.stat, st) {
			d.hot[0], d.hot[i] = hot, d.hot[0]
			return hot.record, true
		}
	}
	file, opened, ok := d.readFile(name)
	if !ok {
		d.owner.corrupt.Add(1)
		return record{}, false
	}
	value, intact := readRecord(file, key, opened.Size)
	end, stable := statAt(int(file.Fd()), "", unix.AT_EMPTY_PATH)
	_ = file.Close()
	if !intact || !sameRecord(opened, st) || !stable || !sameRecord(opened, end) {
		d.owner.corrupt.Add(1)
		return record{}, false
	}
	d.remember(key, st, value)
	return value, true
}

func (d *diskStore) remember(key [32]byte, st unix.Statx_t, value record) {
	d.hot[1] = d.hot[0]
	d.hot[0] = hotRecord{key: key, stat: st, record: value}
}

func (d *diskStore) unlink(name string, expected unix.Statx_t) bool {
	fd := int(d.dir.Fd())
	current, ok := statAt(fd, name, 0)
	return ok && d.privateRecord(current) && sameRecord(current, expected) &&
		unix.Unlinkat(fd, name, 0) == nil
}

func (d *diskStore) addUsed(change int64) {
	d.used += change
	d.owner.used.Store(d.used)
}

func (d *diskStore) prepareQuota(ctx context.Context, limit int64, reclaim bool, busy func() bool) bool {
	if d.writeBlocked || !d.guard.MatchesUsenetIndex(d.index) || ctx.Err() != nil {
		return false
	}
	finish, ok := d.guard.ReserveUsenetMedia(0)
	if !ok {
		return false
	}
	settled := true
	defer func() { finish(settled) }()
	if ctx.Err() != nil || !d.attached() {
		return false
	}
	// An overfull cache after a restart may need several increases to
	// recover its borrowed capacity. An increase never takes more space
	// from a peer than the controller has already released.
	if limit >= d.limit.Load() || limit >= d.used {
		return true
	}
	if !reclaim || busy == nil {
		return false
	}
	// Corrupt or unowned bytes cannot be counted as reclaimable.
	remaining := d.used
	for _, item := range d.entries {
		remaining -= item.bytes
	}
	if remaining > limit {
		return false
	}
	ok = d.trim(ctx, limit, len(d.entries), nil, busy)
	if d.dir.Sync() != nil {
		d.writeBlocked = true
		settled = false
		return false
	}
	return ok
}

func (d *diskStore) trim(ctx context.Context, target int64, count int, keep *[32]byte, busy func() bool) bool {
	if d.used <= target && len(d.entries) <= count {
		return true
	}
	keys := make([][32]byte, 0, len(d.entries))
	for key := range d.entries {
		if keep == nil || key != *keep {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := d.entries[keys[i]].stat.Mtime, d.entries[keys[j]].stat.Mtime
		if a.Sec != b.Sec {
			return a.Sec < b.Sec
		}
		if a.Nsec != b.Nsec {
			return a.Nsec < b.Nsec
		}
		return string(keys[i][:]) < string(keys[j][:])
	})
	for _, key := range keys {
		old := d.entries[key]
		if busy != nil && (!d.attached() || busy()) {
			return false
		}
		if ctx.Err() != nil || !d.unlink(entryName(key), old.stat) {
			return false
		}
		delete(d.entries, key)
		for i, hot := range d.hot {
			if hot.key == key {
				d.hot[i] = hotRecord{}
			}
		}
		d.addUsed(-old.bytes)
		d.owner.evictions.Add(1)
		if d.used <= target && len(d.entries) <= count {
			return true
		}
	}
	return false
}

// saveTarget verifies a known target's identity, or requires the destination
// to be absent. Foreign files and changed records cannot be replaced.
func (d *diskStore) saveTarget(key [32]byte) (old entry, added int, ok bool) {
	if d.writeBlocked || !d.attached() {
		return entry{}, 0, false
	}
	name := entryName(key)
	fd := int(d.dir.Fd())
	if old, exists := d.entries[key]; exists {
		st, ok := statAt(fd, name, 0)
		return old, 0, ok && sameRecord(st, old.stat)
	}
	var st unix.Statx_t
	err := unix.Statx(fd, name, unix.AT_SYMLINK_NOFOLLOW, statMask, &st)
	return entry{}, 1, errors.Is(err, unix.ENOENT)
}

func (d *diskStore) stagingBytes(size int64) int64 {
	return ((size + d.block - 1) / d.block) * d.block
}

func (d *diskStore) canSave(ctx context.Context, key [32]byte, offset, length int64) bool {
	old, added, ok := d.saveTarget(key)
	if !ok || ctx.Err() != nil || unix.Faccessat(int(d.dir.Fd()), ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS) != nil {
		return false
	}
	if added == 0 {
		if covers(old.offset, old.length, offset, length) {
			return true // Save verifies the data before treating it as already covered.
		}
		if !covers(offset, length, old.offset, old.length) {
			return false
		}
	}
	peak := d.stagingBytes(int64(headerSize) + length)
	if peak > d.limit.Load()-old.bytes || !d.couldMakeRoom(ctx, peak, added, key) || ctx.Err() != nil {
		return false
	}
	finish, reserved := d.guard.ReserveUsenetMedia(peak)
	if !reserved {
		return false
	}
	finish(true) // The probe allocated no bytes.
	return ctx.Err() == nil
}

// A real save still evicts oldest-first and validates each victim. Compute
// only what could be reclaimed, retaining the replacement and all bytes not
// associated with evictable inventory records.
func (d *diskStore) couldMakeRoom(ctx context.Context, peak int64, added int, keep [32]byte) bool {
	used, count := d.used, len(d.entries)+added
	if used <= d.limit.Load()-peak && count <= maxEntries {
		return true
	}
	for key, item := range d.entries {
		if ctx.Err() != nil {
			return false
		}
		if key != keep {
			used -= item.bytes
			count--
			if used <= d.limit.Load()-peak && count <= maxEntries {
				return true
			}
		}
	}
	return false
}

func (d *diskStore) save(ctx context.Context, key [32]byte, value record) (saved bool) {
	old, added, ok := d.saveTarget(key)
	if !ok {
		return false
	}
	exists := added == 0
	length := int64(len(value.data))
	if exists {
		if covers(old.offset, old.length, value.offset, length) {
			if _, valid := d.load(key); valid {
				return true
			}
		}
		if !covers(value.offset, length, old.offset, old.length) {
			return false
		}
	}
	size := int64(headerSize) + length
	peak := d.stagingBytes(size)
	if peak > d.limit.Load()-old.bytes || ctx.Err() != nil {
		return false
	}
	finish, reserved := d.guard.ReserveUsenetMedia(peak)
	if !reserved {
		return false
	}
	// The guard's accounting is settled only after all the writes and staged
	// allocations are gone or reflected in synced filesystem metadata.
	settled := true
	defer func() { finish(settled) }()
	if ctx.Err() != nil || !d.attached() {
		return false
	}
	defer func() {
		if d.dir.Sync() != nil {
			settled = false
			saved = false
			d.writeBlocked = true
		}
	}()
	if !d.trim(ctx, d.limit.Load()-peak, maxEntries-added, &key, nil) || ctx.Err() != nil {
		return false
	}
	st, ok := d.publish(ctx, key, value, size, peak, old, exists)
	if !ok {
		settled = !d.writeBlocked
		return false
	}
	allocated := int64(st.Blocks) * 512
	d.entries[key] = entry{stat: st, offset: value.offset, length: length, bytes: allocated}
	d.addUsed(allocated - old.bytes)
	d.remember(key, st, value)
	d.owner.writes.Add(1)
	if d.writeBlocked {
		settled = false
		return false
	}
	return true
}

func (d *diskStore) publish(ctx context.Context, key [32]byte, value record, size, peak int64, old entry, exists bool) (unix.Statx_t, bool) {
	fd := int(d.dir.Fd())
	tmp, err := openChild(fd, ".", unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return unix.Statx_t{}, false
	}
	d.addUsed(peak)
	charged := peak
	defer func() {
		if err := tmp.Close(); err == nil && !d.writeBlocked {
			d.addUsed(-charged)
		} else {
			d.writeBlocked = true
		}
	}()
	tmpFD := int(tmp.Fd())
	h := makeHeader(key, value)
	if unix.Fallocate(tmpFD, 0, 0, size) != nil {
		return unix.Statx_t{}, false
	}
	if _, err := tmp.Write(h[:]); err != nil {
		return unix.Statx_t{}, false
	}
	if _, err := tmp.Write(value.data); err != nil || ctx.Err() != nil || tmp.Sync() != nil || ctx.Err() != nil {
		return unix.Statx_t{}, false
	}
	st, ok := statAt(tmpFD, "", unix.AT_EMPTY_PATH)
	if ok && st.Blocks > uint64(peak/512) {
		d.addUsed(int64(st.Blocks)*512 - peak)
		charged = int64(st.Blocks) * 512
		d.writeBlocked = true
	}
	if !ok || d.writeBlocked || st.Size != uint64(size) || st.Nlink != 0 ||
		st.Mode != unix.S_IFREG|0600 || st.Mnt_id != d.dirStat.Mnt_id || st.Uid != d.dirStat.Uid {
		return unix.Statx_t{}, false
	}
	name := entryName(key)
	stage := stagePrefix + name
	// /proc/self/fd links this process's pinned O_TMPFILE without relying on
	// CAP_DAC_READ_SEARCH for linkat's AT_EMPTY_PATH.
	if err := unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(tmpFD), fd, stage, unix.AT_SYMLINK_FOLLOW); err != nil {
		return unix.Statx_t{}, false
	}
	defer func() {
		if left, present := statAt(fd, stage, 0); present && sameInode(st, left) && !d.unlink(stage, left) {
			d.writeBlocked = true
		}
	}()
	flags := uint(unix.RENAME_NOREPLACE)
	if exists {
		current, present := statAt(fd, name, 0)
		if !present || !sameRecord(current, old.stat) {
			return unix.Statx_t{}, false
		}
		flags = 0
	}
	if ctx.Err() != nil || !d.attached() || unix.Renameat2(fd, stage, fd, name, flags) != nil {
		return unix.Statx_t{}, false
	}
	final, ok := statAt(tmpFD, "", unix.AT_EMPTY_PATH)
	if !ok || !d.privateRecord(final) {
		d.writeBlocked = true
		return unix.Statx_t{}, false
	}
	return final, true
}

func (d *diskStore) close() error {
	d.hot = [2]hotRecord{}
	if d.dir == nil {
		return d.index.Close()
	}
	return errors.Join(d.dir.Close(), d.index.Close())
}
