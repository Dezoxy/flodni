package warmup

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/sys/unix"
)

// ReadStoredCandidate reads a range wholly covered by the current head and tail
// windows. These bytes are only candidates for torrent piece verification. This
// path does not hold a playback handle, update eviction age, or try the network.
func (d *DiskWarmupCache) ReadStoredCandidate(ctx context.Context, hash string, fileID int, size, off int64, p []byte) (n int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	b, err := hex.DecodeString(hash)
	if d == nil || err != nil || len(b) != 20 || hex.EncodeToString(b) != hash ||
		fileID <= 0 || size <= 0 || off < 0 || off > size-int64(len(p)) {
		return 0, io.ErrUnexpectedEOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	defer func() {
		if err != nil {
			clear(p)
		}
	}()
	before := d.removals.Load()
	root, err := os.OpenRoot(d.dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	head := filepath.Base(d.filePath(hash, fileID))
	n, err = readStoredCandidateHead(ctx, root, head, off, p)
	if err != nil {
		return 0, err
	}
	if n < len(p) {
		path := d.tailPath(hash, fileID)
		v, ok := d.tailCoverage.Load(path)
		if !ok {
			return 0, io.ErrUnexpectedEOF
		}
		start := off + int64(n)
		rel, covered := v.(*tailRange).candidateRange(size, start, off+int64(len(p)))
		if !covered {
			return 0, io.ErrUnexpectedEOF
		}
		f, err := openStoredCandidate(root, filepath.Base(path))
		if err != nil {
			return 0, err
		}
		defer func() { _ = f.Close() }()
		if err := readStoredCandidateFile(ctx, f, rel, p[n:]); err != nil {
			return 0, err
		}
		if current, ok := d.tailCoverage.Load(path); !ok || current != v {
			return 0, io.ErrUnexpectedEOF
		}
	}
	if d.removals.Load() != before {
		return 0, io.ErrUnexpectedEOF
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (tr *tailRange) candidateRange(fileSize, start, end int64) (int64, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.size != fileSize || tr.window <= 0 || tr.start != fileSize-tr.window || start < tr.start || end > fileSize {
		return 0, false
	}
	first, last := start-tr.start, end-tr.start
	i := sort.Search(len(tr.ranges), func(i int) bool { return tr.ranges[i].end > first })
	return first, i < len(tr.ranges) && tr.ranges[i].start <= first && tr.ranges[i].end >= last
}

// Lookup with O_NONBLOCK refuses special files without risking a blocked open.
// The separate OS root confines lookups to the configured cache directory.
func openStoredCandidate(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, io.ErrUnexpectedEOF
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || !os.SameFile(info, stat) {
		_ = f.Close()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return f, nil
}

func readStoredCandidateHead(ctx context.Context, root *os.Root, name string, off int64, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f, err := openStoredCandidate(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // the tail may still hold the whole request
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	fd := int(f.Fd())
	data, err := unix.Seek(fd, off, unix.SEEK_DATA)
	if err != nil || data != off {
		// If there is a gap here, or the filesystem cannot establish that
		// this range is dense, only explicitly covered tail bytes may help.
		return 0, nil
	}
	end, err := unix.Seek(fd, off, unix.SEEK_HOLE)
	if err != nil || end <= off {
		return 0, nil
	}
	n := int(min(end-off, int64(len(p))))
	if err := readStoredCandidateFile(ctx, f, off, p[:n]); err != nil {
		return 0, err
	}
	return n, nil
}

func readStoredCandidateFile(ctx context.Context, f *os.File, off int64, p []byte) error {
	for len(p) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunkSize := min(len(p), 256<<10)
		if _, err := f.ReadAt(p[:chunkSize], off); err != nil {
			return err
		}
		off += int64(chunkSize)
		p = p[chunkSize:]
	}
	return nil
}
