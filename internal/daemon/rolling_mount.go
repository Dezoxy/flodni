package daemon

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"flodni/internal/rolling"
	"golang.org/x/sys/unix"
)

// A mount ID alone could identify an ancestor. Require the exact marked
// mount, including its type (ext2 and ext3 share ext4's statfs magic).
func rollingMount(info io.Reader, id uint64, dir string) bool {
	if dir == "/" || id == 0 {
		return false
	}
	want := strconv.FormatUint(id, 10)
	escaped := strings.NewReplacer("\\", `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(dir)
	scan := bufio.NewScanner(info)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		head, fs, ok := strings.Cut(scan.Text(), " - ")
		fields := strings.Fields(head)
		if ok && len(fields) >= 6 && fields[0] == want {
			return fields[4] == escaped && strings.HasPrefix(fs, "ext4 ")
		}
	}
	return false
}

func rollingMarker(fd int) bool {
	marker, err := unix.Openat2(fd, ".flodni-rolling", &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(marker) }()
	var st unix.Stat_t
	return unix.Fstat(marker, &st) == nil && st.Mode == unix.S_IFREG|0600 &&
		st.Nlink == 1 && st.Size == 0 && st.Uid == uint32(os.Geteuid())
}

// Check the same descriptor the writer will retain. Neither a missing
// bind nor a later path swap may redirect activity onto another volume.
func openRollingCache(dir, warmupDir string) *rolling.Store {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil
	}
	root := os.NewFile(uintptr(fd), dir)
	defer func() { _ = root.Close() }()
	var st unix.Statx_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st) != nil ||
		st.Mask&unix.STATX_MNT_ID == 0 || !rollingMarker(fd) {
		return nil
	}
	if warmupDir != "" {
		var other unix.Stat_t
		if unix.Stat(warmupDir, &other) != nil || other.Dev == unix.Mkdev(st.Dev_major, st.Dev_minor) {
			return nil
		}
	}
	info, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	defer func() { _ = info.Close() }()
	if !rollingMount(info, st.Mnt_id, dir) {
		return nil
	}
	store, err := rolling.OpenPinned(root, verifyRolling)
	if err != nil {
		return nil
	}
	return store
}

func startRollingCache(dir, warmupDir string) func() {
	if dir == "" {
		return func() {}
	}
	store := openRollingCache(dir, warmupDir)
	if store == nil {
		logger.Warn("[RollingCache] Private playback mount unavailable, continuing without rolling cache")
		return func() {}
	}
	activeRolling.Store(newRollingCache(store))
	logger.Info("[RollingCache] Private playback mount enabled")
	return func() {
		activeRolling.Store(nil)
		if err := store.Close(); err != nil {
			logger.Warn("[RollingCache] Shutdown failed")
		}
	}
}
