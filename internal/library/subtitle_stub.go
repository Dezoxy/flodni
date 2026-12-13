package library

import (
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"flodni/internal/vfs"

	"golang.org/x/sys/unix"
)

const maxSubtitleStubBytes = 64 << 10

// MatchesSubtitleStub checks the current, physical stub at an AddedFile.Path.
// The source is the configured mount source containing movies and tv. This
// is a passive single-path check, independent of the registry and torrent engine.
func MatchesSubtitleStub(source, path, hash string, fileID int, size int64) bool {
	hash = CanonicalHash(hash)
	if source == "" || path == "" || path != filepath.Clean(path) ||
		len(path) > 4096 || fileID <= 0 || size <= 0 || !reHex40.MatchString(hash) ||
		!strings.EqualFold(filepath.Ext(path), ".mkv") {
		return false
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return false
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(source, path)
	if err != nil || !fs.ValidPath(filepath.ToSlash(rel)) || strings.ContainsAny(rel, "\\\x00") {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 || (parts[0] != "movies" && parts[0] != "tv") {
		return false
	}
	f, err := openSubtitleStub(source, parts)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSubtitleStubBytes {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSubtitleStubBytes+1))
	if err != nil || int64(len(data)) != info.Size() || len(data) > maxSubtitleStubBytes {
		return false
	}
	tvRoot := ""
	if parts[0] == "tv" {
		tvRoot = filepath.Join(source, "tv")
	}
	meta, err := vfs.ParseVideoMetadata(data, info, path, tvRoot)
	if err != nil || meta.Size != size || !matchesSubtitleStream(meta.URL, hash, fileID) {
		return false
	}
	// A replacement may have happened while reading or parsing the outgoing
	// stub. Reopen by name, still without following aliases, before reporting it.
	current, err := openSubtitleStub(source, parts)
	if err != nil {
		return false
	}
	defer func() { _ = current.Close() }()
	now, err := current.Stat()
	return err == nil && os.SameFile(info, now) && now.Size() == info.Size() &&
		now.ModTime().Equal(info.ModTime())
}

func matchesSubtitleStream(rawURL, hash string, fileID int) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || filepath.Base(u.Path) != "stream" {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["link"]) != 1 || len(q["index"]) != 1 {
		return false
	}
	idx, err := strconv.Atoi(q.Get("index"))
	if err != nil || strings.ToLower(q.Get("link")) != hash || idx != fileID {
		return false
	}
	// Match the identity the FUSE resolver would use for this same stub.
	mountHash, mountIndex := vfs.ExtractHashAndIndex(rawURL)
	return mountHash == hash && mountIndex == fileID
}

// Each open names a single component relative to an open directory. Checking
// the parent names first and opening a multi-component path would allow a
// concurrent replacement to insert a symlink after the checks.
func openSubtitleStub(source string, parts []string) (*os.File, error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW
	dir, err := os.OpenFile(source, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	for _, parent := range parts[:len(parts)-1] {
		fd, err := unix.Openat(int(dir.Fd()), parent, dirFlags|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		_ = dir.Close()
		dir = os.NewFile(uintptr(fd), parent)
	}
	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > maxSubtitleStubBytes {
		return nil, os.ErrInvalid
	}
	fd, err := unix.Openat(int(dir.Fd()), leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), leaf), nil
}
