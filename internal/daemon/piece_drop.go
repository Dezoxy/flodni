package daemon

import (
	"fmt"
	"strings"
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

// onPieceHashFailed is the torrstor hook: the piece covering [off, off+n) of the torrent hash
// held data and failed its hash.
func onPieceHashFailed(hash metainfo.Hash, off, n int64) {
	hex := hash.HexString()
	spans := pieceSpansFor(hex, off, n)
	if len(spans) == 0 {
		return // not loaded (anymore): nothing of it is open
	}
	dropPieceCopies(hex, spans, true)
	pieceDropAfter(pieceDropDelay(), func() { dropPieceCopies(hex, spans, false) })
}

// dropPieceCopies drops the copies of each span. abort ends the pump reads over it; the second
// pass leaves them be, since what they read then is the refetch.
func dropPieceCopies(hash string, spans []torr.FileSpan, abort bool) {
	for _, sp := range spans {
		aborted := 0
		if abort {
			aborted = abortPumpReads(hash, sp)
		}
		chunks, ramBytes := dropReadAhead(hash, sp)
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

// abortPumpReads ends the pump reads of the file that the range concerns.
func abortPumpReads(hash string, sp torr.FileSpan) (aborted int) {
	app.activePumps.Range(func(_, v any) bool {
		if ps, ok := v.(*NativePumpState); ok && ps != nil && ps.reader != nil && ps.reader.Invalidate(hash, sp.FileID, sp.Lo, sp.Hi) {
			aborted++
		}
		return true
	})
	return aborted
}

// dropReadAhead drops the read-ahead chunks of every open path of the file. The cache is keyed
// by the path a handle was opened with, and tailFillTargets is the one place that maps a path
// back to its (hash, file): Open stores it under the same n.vMeta.Path the handle takes as h.path.
func dropReadAhead(hash string, sp torr.FileSpan) (chunks int, bytes int64) {
	tailFillTargets.Range(func(k, v any) bool {
		path, ok := k.(string)
		tt, ok2 := v.(tailFillTarget)
		if ok && ok2 && tt.fileID == sp.FileID && strings.EqualFold(tt.hash, hash) {
			c, b := raCache.Drop(path, sp.Lo, sp.Hi)
			chunks, bytes = chunks+c, bytes+b
		}
		return true
	})
	return chunks, bytes
}
