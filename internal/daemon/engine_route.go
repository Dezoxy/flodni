package daemon

import (
	"math"
	"sync/atomic"

	"flodni/internal/gostorm/native"
)

// Engine work includes short and discarded results. FUSE delivery and
// traffic from peers are measured independently.
var engineBytes struct {
	verified, unverified, unobserved, readAhead atomic.Uint64
}

func engineRouteTotals() (demand, verified, unobserved, readAhead uint64) {
	verified = engineBytes.verified.Load()
	unobserved = engineBytes.unobserved.Load()
	demand = verified + engineBytes.unverified.Load() + unobserved
	return demand, verified, unobserved, engineBytes.readAhead.Load()
}

var demandFilePieces = native.FilePiecesBounded

// Snapshot just the requested head before starting the fetch. Tiny pieces
// must not turn a single demand read into an unbounded bitmap scan.
func demandSnapshot(source subtitleFileKey, off int64, n int) *native.FilePieceMap {
	const maxPieces = 256
	if off < 0 || n <= 0 || off > math.MaxInt64-int64(n) {
		return nil
	}
	return demandFilePieces(source.hash, source.fileID, off, off+int64(n), maxPieces)
}

// Account only the returned prefix, including partial first and last pieces.
// Missing observations cannot distinguish incomplete from verified bytes.
func countEngineDemand(pm *native.FilePieceMap, off int64, n int) {
	if n <= 0 {
		return
	}
	var verified, observed int64
	if pm != nil && pm.PieceLen > 0 && pm.First >= 0 && off >= 0 && pm.FileOffset >= 0 &&
		pm.FileOffset <= math.MaxInt64-off && pm.FileOffset+off <= math.MaxInt64-(int64(n)-1) {
		for observed < int64(n) {
			pos := pm.FileOffset + off + observed
			i := pos/pm.PieceLen - int64(pm.First)
			if i < 0 || i >= int64(len(pm.Complete)) {
				break
			}
			size := min(int64(n)-observed, pm.PieceLen-pos%pm.PieceLen)
			if pm.Complete[i] {
				verified += size
			}
			observed += size
		}
	}
	if verified > 0 {
		engineBytes.verified.Add(uint64(verified))
	}
	if verified < observed {
		engineBytes.unverified.Add(uint64(observed - verified))
	}
	if observed < int64(n) {
		engineBytes.unobserved.Add(uint64(int64(n) - observed))
	}
}

func countEngineReadAhead(n int) {
	if n > 0 {
		engineBytes.readAhead.Add(uint64(n))
	}
}
