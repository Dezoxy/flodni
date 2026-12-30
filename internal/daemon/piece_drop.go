package daemon

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/storage/torrstor"
	"flodni/internal/warmup"

	"github.com/anacrolix/torrent/metainfo"
)

// Dropping the copies of a piece that failed its hash (Dezoxy fork). Responsive reads hand
// out bytes before their piece is hashed, and those bytes are copied: into the read-ahead
// cache (the pump and the on-demand fetches) and, without the verification gate, onto the SSD.
// When the engine's hash check fails, the engine's own RAM is refetched, but nothing took the
// daemon's copies back, and a copy that outlives the failure is served again, or handed to
// the SSD once the piece is repaired.
//
// What goes, and what does not:
//   - The read-ahead chunks overlapping the failed bytes, for every open path of that file.
//   - The pump reads in flight over the range, ended with nothing (native.NativeReader.Invalidate):
//     a pump read has no fixed bound, so a delayed drop alone cannot catch what it is about to
//     cache.
//   - The SSD only in legacy mode (no verification gate): it holds bytes nothing verified.
//     In index mode it holds only verified bytes, the one good copy a failed refetch must not
//     take, and the stale RAM bytes that could reach it are dropped above.
//   - Rolling storage also keeps verified copies. An eviction passes only coordinates.
//     Its worker must still copy completed pieces from the engine before publishing.
//
// Fetches that started before the failure can still land after the first drop, up to the
// fetch timeout later: RAM (and the legacy SSD) are dropped once more after it.

// installPieceDropHook wires the engine's piece failure to the handler.
func installPieceDropHook() { torrstor.SetPieceFailHook(onPieceHashFailed) }

// Seams for the tests: the engine's file map, the delay timer and the delay itself.
var (
	pieceSpansFor = func(hash string, off, n int64) []torr.FileSpan {
		return torr.PeekTorrent(hash).FileSpans(off, n)
	}
	pieceDropAfter = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	// pieceDropDelay is how long a fetch started before the failure can still deliver: the
	// engine's own bound on one fetch (native.fetchBlockTimeout, read through its function so
	// the two cannot drift) and a margin for the callback that stores its bytes.
	pieceDropDelay = func() time.Duration { return native.FetchBlockTimeout() + pieceDropMargin }
)

const pieceDropMargin = 500 * time.Millisecond

// Count the mapping once per failure, outside both cleanup passes.
var pieceFailureSpans, pieceFailuresUnmapped atomic.Int64
var pieceReadOverlaps, pieceIncompleteScans, piecePumpInvalidations, pieceChunksDropped atomic.Int64

type pendingPieceReads map[*openFileCount][]*torrentRead

// Reuse the resolved file identity held for quota protection. A path or
// stub index alone cannot establish what a late-resolving handle reads.
// Limit this extra work independently of the mandatory cleanup below.
func piecePendingReads() pendingPieceReads {
	reads := make(pendingPieceReads)
	visited := 0
	fuseReadsInFlight.Range(func(key, owner any) bool {
		visited++
		if visited > 2*dashboardSessionLimit {
			return false
		}
		h, ok := owner.(*MkvHandle)
		r, ranged := key.(*torrentRead)
		if ok && ranged && !h.released.Load() {
			if file := h.openFile.Load(); file != nil && file != handleReleased {
				reads[file] = append(reads[file], r)
			}
		}
		return true
	})
	if visited > 2*dashboardSessionLimit {
		pieceIncompleteScans.Add(1)
		return nil
	}
	return reads
}

func (reads pendingPieceReads) overlaps(hash string, sp torr.FileSpan) int64 {
	if len(reads) == 0 {
		return 0
	}
	file, ok := openFiles.Load(warmup.FileKey{Hash: hash, FileIdx: sp.FileID})
	if !ok {
		return 0
	}
	var count int64
	for _, r := range reads[file.(*openFileCount)] {
		if r.off < sp.Hi && r.end > sp.Lo {
			count++
		}
	}
	return count
}

// onPieceHashFailed is the torrstor hook: the piece covering [off, off+n) of the torrent hash
// held data and failed its hash.
func onPieceHashFailed(hash metainfo.Hash, off, n int64) {
	hex := hash.HexString()
	spans := pieceSpansFor(hex, off, n)
	if len(spans) == 0 {
		pieceFailuresUnmapped.Add(1)
		return // not loaded (anymore): nothing of it is open
	}
	pieceFailureSpans.Add(int64(len(spans)))
	dropPieceCopies(hex, spans, true)
	pieceDropAfter(pieceDropDelay(), func() { dropPieceCopies(hex, spans, false) })
}

// dropPieceCopies drops the copies of each span. abort ends the pump reads over it; the second
// pass leaves them be, since what they read then is the refetch.
func dropPieceCopies(hash string, spans []torr.FileSpan, abort bool) {
	var reads pendingPieceReads
	if abort {
		reads = piecePendingReads()
	}
	for _, sp := range spans {
		aborted := 0
		if abort {
			pieceReadOverlaps.Add(reads.overlaps(hash, sp))
			aborted = abortPumpReads(hash, sp)
			piecePumpInvalidations.Add(int64(aborted))
		}
		chunks, ramBytes := dropReadAhead(hash, sp)
		pieceChunksDropped.Add(int64(chunks))
		var headCut int64
		var tail bool
		ssd := "kept (index mode)"
		if warmup.DiskWarmup != nil && warmup.RangeVerified == nil {
			headCut, tail = warmup.DiskWarmup.DropRange(hash, sp.FileID, sp.Lo, sp.Hi, sp.Size)
			ssd = "legacy"
		}
		logger.Info(fmt.Sprintf("[HashFail] piece failed its hash: dropped %d RAM chunks (%d KiB), %d pump reads ended, SSD %s: head cut %d KiB, tail dropped %v (file %d, range %d-%d, torrent %s, first pass %v)",
			chunks, ramBytes>>10, aborted, ssd, headCut>>10, tail, sp.FileID, sp.Lo, sp.Hi, shortHash(hash), abort),
			"hash", shortHash(hash), "file_id", sp.FileID, "lo", sp.Lo, "hi", sp.Hi, "ram_chunks", chunks,
			"ram_bytes", ramBytes, "pumps_aborted", aborted, "head_cut", headCut, "tail_dropped", tail, "first_pass", abort)
	}
}

func shortHash(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}

// abortPumpReads counts signals to active reads. Invalidate includes stream
// read-ahead slack and may signal the same read again before it returns.
func abortPumpReads(hash string, sp torr.FileSpan) (aborted int) {
	app.activePumps.Range(func(_, v any) bool {
		if ps, ok := v.(*NativePumpState); ok && ps != nil && ps.reader != nil && ps.reader.Invalidate(hash, sp.FileID, sp.Lo, sp.Hi) {
			aborted++
		}
		return true
	})
	return aborted
}

// pathFile names a file a path was opened as: the read-ahead cache is keyed by the path, the
// engine and the SSD by (hash, fileID).
type pathFile struct {
	path   string
	hash   string
	fileID int
}

// openPathFiles records every (path, hash, fileID) a handle or pump has worked with, so a hash
// failure can find the paths that may hold chunks of a file. It is its own registry: the maps
// that already link a path to a file (tailFillTargets) also drive the stop-webhook tail fill,
// the played mark and the session check, and a handle whose hash resolves late has none.
// Entries stay until the path is unlinked, so the size is bounded by the files the mount
// knows (a path that resolves to another file over time keeps one entry for each).
var openPathFiles sync.Map // pathFile -> struct{}

// notePathFile records that path serves (hash, fileID). Idempotent, lock-free: callers may
// hold a handle's lock.
func notePathFile(path, hash string, fileID int) {
	if path == "" || hash == "" {
		return
	}
	openPathFiles.Store(pathFile{path, strings.ToLower(hash), fileID}, struct{}{})
}

// forgetPathFiles drops every entry of path, where the path itself goes (unlink).
func forgetPathFiles(path string) {
	openPathFiles.Range(func(k, _ any) bool {
		if pf := k.(pathFile); pf.path == path {
			openPathFiles.Delete(k)
		}
		return true
	})
}

// dropReadAhead drops the read-ahead chunks of every path known to serve the file.
func dropReadAhead(hash string, sp torr.FileSpan) (chunks int, bytes int64) {
	hash = strings.ToLower(hash)
	openPathFiles.Range(func(k, _ any) bool {
		if pf := k.(pathFile); pf.fileID == sp.FileID && pf.hash == hash {
			c, b := raCache.Drop(pf.path, sp.Lo, sp.Hi)
			chunks, bytes = chunks+c, bytes+b
		}
		return true
	})
	return chunks, bytes
}
