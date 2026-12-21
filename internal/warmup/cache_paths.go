package warmup

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// cleanCacheDir normalizes an operator-selected directory independently of
// the untrusted cache filenames. Relative paths are rooted at startup's cwd.
func cleanCacheDir(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", os.ErrInvalid
	}
	dir, err := filepath.Abs(path)
	if err != nil || dir == "/" {
		return "", os.ErrInvalid
	}
	// A symlink before ".." can make lexical cleanup switch directories.
	// Keep such an existing path only when both spellings open the same inode.
	named := false
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		switch part {
		case "", ".":
		case "..":
			if named {
				if !sameCacheDirectory(path, dir) {
					return "", os.ErrInvalid
				}
				return dir, nil
			}
		default:
			named = true
		}
	}
	return dir, nil
}

func sameCacheDirectory(raw, clean string) bool {
	a, err := os.OpenRoot(raw)
	if err != nil {
		return false
	}
	defer func() { _ = a.Close() }()
	b, err := os.OpenRoot(clean)
	if err != nil {
		return false
	}
	defer func() { _ = b.Close() }()
	left, leftErr := a.Stat(".")
	right, rightErr := b.Stat(".")
	return leftErr == nil && rightErr == nil && os.SameFile(left, right)
}

// openCacheDir never creates directories. An operator-selected directory alias
// is allowed, but an alias of the filesystem root is not a usable cache.
func openCacheDir(dir string) (*os.Root, error) {
	if _, err := cleanCacheDir(dir); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	system, systemErr := os.Stat("/")
	if err != nil || systemErr != nil || os.SameFile(info, system) {
		_ = root.Close()
		return nil, os.ErrInvalid
	}
	return root, nil
}

// prepareCacheDir is the only recursive directory creation path, for an
// unguarded cache at startup. Root the missing suffix in an existing ancestor.
func prepareCacheDir(dir string) (*os.Root, bool, error) {
	root, err := openCacheDir(dir)
	if !errors.Is(err, os.ErrNotExist) {
		return root, err == nil, err
	}
	for ancestor := filepath.Dir(dir); ; ancestor = filepath.Dir(ancestor) {
		root, err = os.OpenRoot(ancestor)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || ancestor == filepath.Dir(ancestor) {
			return nil, false, err
		}
	}
	defer func() { _ = root.Close() }()
	suffix, err := filepath.Rel(root.Name(), dir)
	if err != nil || !filepath.IsLocal(suffix) || suffix == "." {
		return nil, false, os.ErrInvalid
	}
	if err := root.MkdirAll(suffix, 0755); err != nil {
		return nil, false, err
	}
	cache, err := root.OpenRoot(suffix)
	if err != nil {
		return nil, false, err
	}
	info, err := cache.Stat(".")
	system, systemErr := os.Stat("/")
	if err != nil || systemErr != nil || os.SameFile(info, system) {
		_ = cache.Close()
		return nil, false, os.ErrInvalid
	}
	return cache, false, nil
}

func validCacheLeaf(name string) bool {
	return filepath.IsLocal(name) && name != "." && filepath.Base(name) == name &&
		!strings.ContainsAny(name, "\\\x00")
}

func cacheLeaf(dir, path string) (string, error) {
	leaf, ok := strings.CutPrefix(path, dir+string(filepath.Separator))
	if !ok || !validCacheLeaf(leaf) {
		return "", os.ErrInvalid
	}
	return leaf, nil
}

func (d *DiskWarmupCache) cacheRoot() (*os.Root, func(), error) {
	if d.allocation != nil {
		if d.allocation.root == nil {
			return nil, nil, errAllocationMount
		}
		return d.allocation.root, func() {}, nil
	}
	root, err := openCacheDir(d.dir)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

func readCacheDir(root *os.Root) ([]os.DirEntry, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.ReadDir(-1)
}

// statCacheFile only reports metadata for windows openCacheLeaf can serve.
func (d *DiskWarmupCache) statCacheFile(path string) (os.FileInfo, error) {
	name, err := cacheLeaf(d.dir, path)
	if err != nil {
		return nil, err
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return nil, err
	}
	defer release()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return info, nil
}

func (d *DiskWarmupCache) cacheFileMissing(path string) bool {
	_, err := d.statCacheFile(path)
	return os.IsNotExist(err)
}

// The validated filename is one component. Openat with O_NOFOLLOW also
// refuses symbolic links within the cache, preserving exact window identity.
func openCacheLeaf(root *os.Root, name string, flags int, perm os.FileMode) (*os.File, error) {
	if !validCacheLeaf(name) {
		return nil, os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(perm))
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(fd), filepath.Join(root.Name(), name))
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, os.ErrInvalid
	}
	return file, nil
}

func (d *DiskWarmupCache) openCacheFile(path string, flags int, perm os.FileMode) (*os.File, error) {
	name, err := cacheLeaf(d.dir, path)
	if err != nil {
		return nil, err
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return nil, err
	}
	defer release()
	return openCacheLeaf(root, name, flags, perm)
}

func (d *DiskWarmupCache) createStage() (*os.File, string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, "", err
	}
	path := filepath.Join(d.dir, fillStagePrefix+hex.EncodeToString(id[:]))
	f, err := d.openCacheFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	return f, path, err
}

func (d *DiskWarmupCache) removeCacheFile(path string) error {
	name, err := cacheLeaf(d.dir, path)
	if err != nil {
		return err
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return err
	}
	defer release()
	return root.Remove(name)
}

func (d *DiskWarmupCache) renameCacheFile(oldPath, newPath string) error {
	oldName, err := cacheLeaf(d.dir, oldPath)
	if err != nil {
		return err
	}
	newName, err := cacheLeaf(d.dir, newPath)
	if err != nil {
		return err
	}
	root, release, err := d.cacheRoot()
	if err != nil {
		return err
	}
	defer release()
	return root.Rename(oldName, newName)
}
