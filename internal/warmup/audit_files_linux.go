package warmup

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	errAuditUnsafe      = errors.New("unsafe cache entry")
	errAuditChanged     = errors.New("cache changed during audit")
	errAuditUnsupported = errors.New("unsupported audit evidence")
)

// No path cleanup or alias resolution. The operator names the real local
// index explicitly. Neither enumeration nor reads may refresh access times.
func openAuditDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errAuditUnsafe
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOATIME,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil {
		var system os.FileInfo
		system, err = os.Stat("/")
		if err == nil && os.SameFile(info, system) {
			err = errAuditUnsafe
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func auditDirectoryUnchanged(dir *os.File, before os.FileInfo) error {
	current, err := openAuditDirectory(dir.Name())
	if err != nil {
		return errAuditChanged
	}
	defer func() { _ = current.Close() }()
	now, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, now) || before.Sys().(*syscall.Stat_t).Ctim != now.Sys().(*syscall.Stat_t).Ctim {
		return errAuditChanged
	}
	return nil
}

// Pin without opening a device, blocking on a FIFO or crossing a mount.
// Only reopen a single-link regular file through its pinned descriptor.
func auditPin(dir *os.File, name string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Openat2(int(dir.Fd()), name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

type auditFile struct {
	*os.File
	version os.FileInfo
}

func openAuditFile(dir *os.File, name string) (auditFile, error) {
	pin, info, err := auditPin(dir, name)
	if err != nil {
		return auditFile{}, err
	}
	defer func() { _ = pin.Close() }()
	if !singleCheckFile(info) {
		return auditFile{}, errAuditUnsafe
	}
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(int(pin.Fd())), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOATIME|unix.O_NONBLOCK, 0)
	if err != nil {
		// A missing procfs entry is an environment failure, not a missing proof.
		if errors.Is(err, unix.ENOENT) {
			err = errAuditUnsupported
		}
		return auditFile{}, err
	}
	f := os.NewFile(uintptr(fd), name)
	now, err := f.Stat()
	if err == nil && !sameCheckedVersion(info, now) {
		err = errAuditChanged
	}
	if err != nil {
		_ = f.Close()
		return auditFile{}, err
	}
	return auditFile{f, info}, nil
}

func (f auditFile) current(dir *os.File) error {
	pin, info, err := auditPin(dir, f.Name())
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return errAuditChanged
		}
		return err
	}
	defer func() { _ = pin.Close() }()
	if !sameCheckedVersion(f.version, info) {
		return errAuditChanged
	}
	return nil
}

// A sparse hole reads as zeros, even when none of the bytes were written.
// Never certify those zeros or report the gap as a digest mismatch.
func (f auditFile) dense(off, n int64) (bool, error) {
	if off+n > f.version.Size() {
		return false, nil
	}
	fd := int(f.Fd())
	start, err := seekFn(fd, off, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) {
		return false, nil
	}
	if err != nil || start != off {
		return false, err
	}
	hole, err := seekFn(fd, off, unix.SEEK_HOLE)
	return hole >= off+n, err
}
