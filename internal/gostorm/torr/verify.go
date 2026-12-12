package torr

import (
	"context"
	"errors"
	"io"
	"time"

	"flodni/internal/gostorm/settings"

	"github.com/anacrolix/torrent"
)

// ProbeRead is evidence from a bounded read of a stored file. Only a fresh
// completion in this range proves that the swarm supplied data. Useful bytes
// arriving anywhere on the torrent rule out a negative verdict.
type ProbeRead struct {
	Bytes                      int
	Cached, Verified, Progress bool
	Peers                      int
	ReadTime                   time.Duration // excludes setup, close and final status checks
}

var ErrProbeFile = errors.New("unavailable probe file or invalid range")

// ProbeRange uses the engine's strict reader directly, independent of the
// mount's responsive mode and playback read-ahead. It never sets persistent
// piece priorities. The caller must bound the read.
func (t *Torrent) ProbeRange(ctx context.Context, fileID int, size, off int64, p []byte, timeout time.Duration) (ProbeRead, error) {
	until, bounded := ctx.Deadline()
	if !bounded || timeout <= 0 || len(p) == 0 || len(p) > 1<<20 || off < 0 || size <= 0 ||
		off > size-int64(len(p)) || settings.MaxSize > 0 && size > settings.MaxSize {
		return ProbeRead{}, ErrProbeFile
	}
	if err := ctx.Err(); err != nil {
		return ProbeRead{}, err
	}
	tt, f, ok := t.fileByID(fileID)
	if !ok || f.Length() != size {
		return ProbeRead{}, ErrProbeFile
	}
	first, last, ok := pieceSpan(f.Offset()+off, int64(len(p)), tt.Info().PieceLength)
	if !ok {
		return ProbeRead{}, ErrProbeFile
	}
	verified := func() int {
		n := 0
		for i := first; i <= last; i++ {
			if tt.PieceState(i).Complete {
				n++
			}
		}
		return n
	}
	start := tt.Stats()
	before := verified()
	total := last - first + 1
	if before == total {
		return ProbeRead{Cached: true}, nil
	}
	// This reader doesn't participate in the playback cache's window or
	// active-reader count, so explicitly keep the wrapper alive for the read.
	t.AddExpiredTime(min(time.Until(until), timeout))
	reader := f.NewReader()
	n, elapsed, err := readProbe(ctx, reader, off, p, timeout)
	// Even zero readahead leaves the reader interested in its next byte.
	// Release that priority before taking the final engine snapshots.
	_ = reader.Close()
	if t.UnderlyingTorrent() != tt {
		return ProbeRead{}, ErrProbeFile
	}
	after := verified()
	end := tt.Stats()
	return ProbeRead{
		Bytes: n, ReadTime: elapsed, Verified: after == total, Peers: end.ActivePeers,
		Progress: before != after || start.BytesReadUsefulData.Int64() != end.BytesReadUsefulData.Int64(),
	}, err
}

func readProbe(ctx context.Context, r torrent.Reader, off int64, p []byte, timeout time.Duration) (int, time.Duration, error) {
	end := off + int64(len(p))
	r.SetReadaheadFunc(func(c torrent.ReadaheadContext) int64 {
		return max(0, end-c.CurrentPos)
	})
	if _, err := r.Seek(off, io.SeekStart); err != nil {
		return 0, 0, err
	}
	// Setup can block on engine locks. Only time waiting for data is
	// evidence, and a shortened outer deadline cannot supply a full sample.
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if until, ok := ctx.Deadline(); ok && time.Until(until) < timeout {
		return 0, 0, context.DeadlineExceeded
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	total := 0
	for total < len(p) {
		n, err := r.ReadContext(ctx, p[total:])
		total += n
		if err != nil {
			if err == io.EOF && total == len(p) {
				return total, time.Since(start), nil
			}
			return total, time.Since(start), err
		}
		if n == 0 {
			return total, time.Since(start), io.ErrNoProgress
		}
	}
	return total, time.Since(start), nil
}

// RangeVerified reports whether every piece covering [off, off+n) of file fileID has
// passed its checksum (Dezoxy fork). fileID is the 1-based id Status() gives the file,
// numbered over the files sorted by path.
func (t *Torrent) RangeVerified(fileID int, off, n int64) bool {
	tt, first, last, ok := t.rangePieces(fileID, off, n)
	if !ok {
		return false
	}
	for i := first; i <= last; i++ {
		if !tt.PieceState(i).Complete {
			return false
		}
	}
	return true
}

// VerifiedPieces counts the pieces covering [off, off+n) of file fileID that have passed
// their checksum, and how many pieces cover it (Dezoxy fork). Piece storage is RAM only,
// so a piece that was not complete and is now came from the swarm: warmup compares the
// count before and after a fill chunk to tell delivery from bytes the engine already held.
// A missing torrent or an unresolvable range counts as 0, 0.
func (t *Torrent) VerifiedPieces(fileID int, off, n int64) (verified, total int) {
	tt, first, last, ok := t.rangePieces(fileID, off, n)
	if !ok {
		return 0, 0
	}
	for i := first; i <= last; i++ {
		total++
		if tt.PieceState(i).Complete {
			verified++
		}
	}
	return verified, total
}

// DeliveredAt reports the latest time the swarm delivered a piece covering
// [off, off+n) of file fileID, and how many of those pieces carry a delivery stamp
// (Dezoxy fork). The stamp is set when the engine's cache completes the piece and
// outlives the piece's bytes. A missing torrent, cache or range gives the zero time, 0.
func (t *Torrent) DeliveredAt(fileID int, off, n int64) (time.Time, int) {
	if t == nil {
		return time.Time{}, 0
	}
	cache := t.cache // one snapshot, as NewReader does
	if cache == nil {
		return time.Time{}, 0
	}
	_, first, last, ok := t.rangePieces(fileID, off, n)
	if !ok {
		return time.Time{}, 0
	}
	unix, pieces := cache.LastDelivery(first, last)
	if pieces == 0 {
		return time.Time{}, 0
	}
	return time.Unix(unix, 0), pieces
}

// RequestRange asks the swarm for every whole piece covering [off, off+n) of file
// fileID. A scan reads part of a piece, and a piece is hashed only once all of it,
// including any part in a neighbouring file, has arrived: without this the rest is never
// requested and the block never verifies (Dezoxy fork).
func (t *Torrent) RequestRange(fileID int, off, n int64) {
	if tt, first, last, ok := t.rangePieces(fileID, off, n); ok {
		requestIncomplete(tt, first, last)
	}
}

// requestIncomplete raises the incomplete pieces of [first, last] to Normal, one
// DownloadPieces call per contiguous run. DownloadPieces raises complete pieces too, and a
// priority on a complete piece is never cleared (only MarkComplete or RAM eviction do),
// while the engine spends its storage cap on it.
func requestIncomplete(tt *torrent.Torrent, first, last int) {
	for _, r := range incompleteRuns(first, last, func(i int) bool { return tt.PieceState(i).Complete }) {
		tt.DownloadPieces(r[0], r[1])
	}
}

// incompleteRuns returns the contiguous runs [begin, end) of pieces in [first, last] for
// which complete is false.
func incompleteRuns(first, last int, complete func(int) bool) (runs [][2]int) {
	for i := first; i <= last; i++ {
		if complete(i) {
			continue
		}
		if n := len(runs); n > 0 && runs[n-1][1] == i {
			runs[n-1][1] = i + 1
		} else {
			runs = append(runs, [2]int{i, i + 1})
		}
	}
	return runs
}

// rangePieces resolves a file range to its pieces on one snapshot of the torrent.
func (t *Torrent) rangePieces(fileID int, off, n int64) (*torrent.Torrent, int, int, bool) {
	if n <= 0 || off < 0 {
		return nil, 0, 0, false
	}
	tt, f, ok := t.fileByID(fileID)
	if !ok || off+n > f.Length() {
		return nil, 0, 0, false
	}
	first, last, ok := pieceSpan(f.Offset()+off, n, tt.Info().PieceLength)
	return tt, first, last, ok
}

// FileLength is the length of file fileID, resolved through Status() like the engine
// reader does (Dezoxy fork). It lets the warmer check a stub's size against the file
// its index names. A missing torrent or an unknown id gives 0, false.
func (t *Torrent) FileLength(fileID int) (int64, bool) {
	_, f, ok := t.fileByID(fileID)
	if !ok {
		return 0, false
	}
	return f.Length(), true
}

// fileByID resolves a Status() file id on one snapshot of the torrent.
func (t *Torrent) fileByID(fileID int) (*torrent.Torrent, *torrent.File, bool) {
	if t == nil {
		return nil, nil, false
	}
	tt := t.UnderlyingTorrent() // drop() may nil the field; use one snapshot throughout
	if !InfoReady(tt) {
		return nil, nil, false
	}
	// Resolve the id through Status() and match by path, exactly as Stream does: ids
	// come from Status()'s cached order, which a fresh sort need not reproduce.
	var path string
	for _, fs := range t.Status().FileStats {
		if fs != nil && fs.Id == fileID {
			path = fs.Path
			break
		}
	}
	if path == "" {
		return nil, nil, false
	}
	for _, tf := range tt.Files() {
		if tf.Path() == path {
			return tt, tf, true
		}
	}
	return nil, nil, false
}

// pieceSpan returns the first and last piece covering n bytes at torrent offset off.
func pieceSpan(off, n, pieceLen int64) (first, last int, ok bool) {
	if pieceLen <= 0 || n <= 0 || off < 0 {
		return 0, 0, false
	}
	return int(off / pieceLen), int((off + n - 1) / pieceLen), true
}
