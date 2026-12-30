package retention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"flodni/internal/atomicfile"

	"golang.org/x/sys/unix"
)

const (
	stateDir          = ".retirement"
	reportFile        = "report.json"
	stateFile         = "state.json"
	stateLimit        = 8 << 20
	maxCatalogEntries = 65536
)

var errUnsafe = errors.New("cannot establish safe catalog maintenance conditions")

// Never follow a symlink, including in an ancestor of a supplied root.
// The proc path only adapts a pinned descriptor to existing path-based APIs.
func pinned(d *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", d.Fd()) }

func openAt(parent *os.File, name string, flags uint64) (*os.File, error) {
	fd := unix.AT_FDCWD
	if parent != nil {
		fd = int(parent.Fd())
	}
	var resolve uint64 = unix.RESOLVE_NO_SYMLINKS
	if parent != nil {
		resolve |= unix.RESOLVE_NO_XDEV | unix.RESOLVE_BENEATH
	}
	if flags&unix.O_PATH == 0 {
		flags |= unix.O_NONBLOCK
	}
	n, err := unix.Openat2(fd, name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | flags, Resolve: resolve})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(n), name), nil
}

func openDirectory(parent *os.File, name string) (*os.File, error) {
	return openAt(parent, name, unix.O_DIRECTORY)
}

func owner(st os.FileInfo) int { return int(st.Sys().(*syscall.Stat_t).Uid) }

func privateDir(d *os.File, uid int) bool {
	st, err := d.Stat()
	return err == nil && st.Mode() == os.ModeDir|0700 && owner(st) == uid
}

func current(parent, d *os.File) bool {
	check, err := openDirectory(parent, d.Name())
	if err != nil {
		return false
	}
	defer func() { _ = check.Close() }()
	a, err := check.Stat()
	b, other := d.Stat()
	return err == nil && other == nil && os.SameFile(a, b)
}

func lockCatalog(dir string, mode int) (*os.File, error) {
	d, err := openDirectory(nil, dir)
	if err != nil {
		return nil, errUnsafe
	}
	if unix.Flock(int(d.Fd()), mode|unix.LOCK_NB) != nil || !current(nil, d) {
		_ = d.Close()
		return nil, errUnsafe
	}
	return d, nil
}

// LockDaemon holds a shared lock on the catalog through provider shutdown.
// Callers must close the returned descriptor on all exit paths.
func LockDaemon(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errUnsafe
	}
	return lockCatalog(dir, unix.LOCK_SH)
}

// DaemonCurrent checks that the directory used for catalog loading still
// has the same device and inode as the shared lock.
func DaemonCurrent(lock *os.File) bool { return current(nil, lock) }

// Each enumeration starts at offset zero, even when rechecking the same
// pinned root. Never allocate a full directory listing before enforcing caps.
func eachName(ctx context.Context, d *os.File, remaining *int, visit func(string) error) error {
	dir, err := openDirectory(d, ".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	for {
		names, err := dir.Readdirnames(128)
		for _, name := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if *remaining <= 0 {
				return errUnsafe
			}
			*remaining--
			if err := visit(name); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type identity struct {
	Device, Inode uint64
}

func fileID(d *os.File) (identity, error) {
	st, err := d.Stat()
	if err != nil {
		return identity{}, err
	}
	s := st.Sys().(*syscall.Stat_t)
	return identity{s.Dev, s.Ino}, nil
}

// Ctime and inode detect replacement even if the bytes are identical.
// Digest also binds sealed envelopes, whose release IDs cover layout alone.
type stamp struct {
	ID      identity
	Changed int64
	Size    int64
	Digest  string
}

func (s stamp) total() Total { return Total{1, s.Size} }

func metadata(d *os.File, name string, limit int64) (stamp, error) {
	info, err := os.Lstat(pinned(d) + "/" + name)
	if err != nil {
		return stamp{}, err
	}
	parent, err := d.Stat()
	if err != nil || info.Mode() != 0600 || owner(info) != owner(parent) || info.Size() > limit {
		return stamp{}, errUnsafe
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 {
		return stamp{}, errUnsafe
	}
	return stamp{ID: identity{st.Dev, st.Ino}, Changed: st.Ctim.Nano(), Size: st.Size}, nil
}

func readFile(d *os.File, name string, limit int64) ([]byte, stamp, error) {
	before, err := metadata(d, name, limit)
	if err != nil {
		return nil, stamp{}, err
	}
	if before.Size < 1 {
		return nil, stamp{}, errUnsafe
	}
	f, err := openAt(d, name, 0)
	if err != nil {
		return nil, stamp{}, errUnsafe
	}
	defer func() { _ = f.Close() }()
	id, err := fileID(f)
	if err != nil || id != before.ID {
		return nil, stamp{}, errUnsafe
	}
	data, err := io.ReadAll(io.LimitReader(f, before.Size+1))
	after, statErr := metadata(d, name, limit)
	if err != nil || statErr != nil || int64(len(data)) != before.Size || before != after {
		return nil, stamp{}, errUnsafe
	}
	before.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	return data, before, nil
}

// Atomic writes can leave a private temporary file after power loss.
// Ignore these unpublished bytes, never remove or interpret them.
func interruptedWrite(d *os.File, name string) bool {
	tail, ok := strings.CutPrefix(name, ".stub-tmp-")
	if !ok || len(tail) != 26 {
		return false
	}
	for _, ch := range tail {
		if (ch < 'A' || ch > 'Z') && (ch < '2' || ch > '7') {
			return false
		}
	}
	_, err := metadata(d, name, stateLimit)
	return err == nil
}

func readJSON(d *os.File, name string, limit int64, v any) error {
	data, _, err := readFile(d, name, limit)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, v) != nil {
		return errUnsafe
	}
	canonical, err := json.Marshal(v)
	if err != nil || !bytes.Equal(data, canonical) {
		return errUnsafe
	}
	return nil
}

func writeJSON(d *os.File, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil || len(data) > stateLimit {
		return errUnsafe
	}
	root, err := os.OpenRoot(pinned(d))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := atomicfile.WriteFileAt(root, name, data, 0600); err != nil {
		return err
	}
	return d.Sync()
}

func subdir(parent *os.File, name string, create bool) (*os.File, error) {
	if create {
		err := unix.Mkdirat(int(parent.Fd()), name, 0700)
		if err == nil {
			if err := parent.Sync(); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	d, err := openDirectory(parent, name)
	if err != nil {
		return nil, err
	}
	if !privateDir(d, os.Geteuid()) {
		_ = d.Close()
		return nil, errUnsafe
	}
	return d, nil
}
