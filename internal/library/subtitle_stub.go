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
	identity, err := inspectSubtitleStub(source, path, parts)
	return err == nil && identity.Hash == hash && identity.FileID == fileID && identity.Size == size
}

func inspectSubtitleStub(source, path string, parts []string) (SubtitleStub, error) {
	out := SubtitleStub{Kind: parts[0], Path: path}
	f, err := openSubtitleStub(source, parts)
	if err != nil {
		return out, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSubtitleStubBytes {
		return out, os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSubtitleStubBytes+1))
	if err != nil {
		return out, err
	}
	if int64(len(data)) != info.Size() || len(data) > maxSubtitleStubBytes {
		return out, os.ErrInvalid
	}
	tvRoot := ""
	if parts[0] == "tv" {
		tvRoot = filepath.Join(source, "tv")
	}
	meta, err := vfs.ParseVideoMetadata(data, info, path, tvRoot)
	if err != nil || meta.Size <= 0 {
		return out, os.ErrInvalid
	}
	hash, fileID, ok := subtitleStreamIdentity(meta.URL)
	if !ok {
		return out, os.ErrInvalid
	}
	// A replacement may have happened while parsing. Reopen by name,
	// without following aliases, before reporting the original identity.
	current, err := openSubtitleStub(source, parts)
	if err != nil {
		return out, err
	}
	defer func() { _ = current.Close() }()
	now, err := current.Stat()
	if err != nil {
		return out, err
	}
	if !os.SameFile(info, now) || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return out, os.ErrInvalid
	}
	out.Hash, out.FileID, out.Size = hash, fileID, meta.Size
	return out, nil
}

func subtitleStreamIdentity(rawURL string) (string, int, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || filepath.Base(u.Path) != "stream" {
		return "", 0, false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["link"]) != 1 || len(q["index"]) != 1 {
		return "", 0, false
	}
	hash := strings.ToLower(q.Get("link"))
	fileID, err := strconv.Atoi(q.Get("index"))
	if err != nil || fileID <= 0 || !reHex40.MatchString(hash) {
		return "", 0, false
	}
	// Match the identity the FUSE resolver would use for this same stub.
	mountHash, mountIndex := vfs.ExtractHashAndIndex(rawURL)
	return hash, fileID, mountHash == hash && mountIndex == fileID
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
