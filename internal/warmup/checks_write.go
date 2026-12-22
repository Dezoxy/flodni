package warmup

import (
	"crypto/sha256"
	"errors"
	"os"
	"sort"
)

// Any intervening removal can invalidate work queued before verification.
// The ordinary cache keeps its original write behavior.
func (d *DiskWarmupCache) writeGeneration() int64 {
	if d.verifyBlocks {
		return d.removals.Load()
	}
	return 0
}

func (d *DiskWarmupCache) currentWindow(path string, opened os.FileInfo) bool {
	current, err := d.statCacheFile(path)
	return err == nil && singleCheckFile(opened) && singleCheckFile(current) && os.SameFile(opened, current)
}

// Called with tailMu held, after the media writer has published the final
// descriptor and charged its allocation. A missing check leaves a cache miss.
// Coverage and fill progress alone do not prove any bytes to a checked reader.
func (d *DiskWarmupCache) recordWindowChecks(key FileKey, size int64, tail bool, media *os.File, off int64, verified []byte, held bool) {
	if err := d.sealWindowWithPermit(key, size, tail, media, off, verified, held); err != nil {
		logf.Warn("[DiskWarmup] block checks unavailable after cache write")
	}
}

// A staged replacement has a new descriptor. End non-final writes on a
// block boundary so the next one never needs a fragment from its predecessor.
func (d *DiskWarmupCache) fillLength(off, remaining int64) int64 {
	if d.verifyBlocks && remaining > fillChunk {
		return fillChunk - off%checkBlockSize
	}
	return min(fillChunk, remaining)
}

// Account the companion being staged as well as a previous publication.
// The head finishes first, so only its net growth overlaps a tail stage.
// Called with tailMu held. Complete legacy windows acquire no checks here.
func (d *DiskWarmupCache) fillChecksPeak(hpath, tpath string, have, head, tail int64) int64 {
	var growth, peak int64
	if have < head {
		peak = checksFootprint(head)
		growth = max(0, peak-d.ledger[hpath+checksSuffix])
		if head-have > fillChunk {
			peak += growth
		}
	}
	if gaps := d.tailGaps(tpath, tail); len(gaps) > 0 {
		stage := checksFootprint(tail)
		if len(gaps) > 1 || gaps[0].end-gaps[0].start > fillChunk {
			stage += max(0, stage-d.ledger[tpath+checksSuffix])
		}
		peak = max(peak, growth+stage)
	}
	return peak
}

// Two 4 GiB windows need about 2048 fetches. Bound extra entries for
// fragmented gaps instead of retaining arbitrary amounts of metadata.
const maxRollingProofs = 4096

type rollingProof struct {
	start, end int64 // compact offsets within this fill's unlinked scratch file
	digest     [sha256.Size]byte
}

var errRollingProof = errors.New("warmup fill: rolling scratch verification failed")

// A scan may have advanced either window, shifting a replay across fetch
// boundaries. Read each intersecting original fetch in full. Copy only from
// the same private buffer whose digest matched.
func checkedReplay(f *os.File, proofs []rollingProof) func(int64, []byte) error {
	var scratch []byte
	return func(off int64, dst []byte) error {
		i := sort.Search(len(proofs), func(i int) bool { return proofs[i].end > off })
		for len(dst) > 0 {
			if i >= len(proofs) || off < proofs[i].start {
				return errRollingProof
			}
			p := proofs[i]
			n := p.end - p.start
			if off == p.start && int64(len(dst)) == n {
				if _, err := f.ReadAt(dst, off); err != nil || sha256.Sum256(dst) != p.digest {
					return errRollingProof
				}
				return nil
			}
			if scratch == nil {
				scratch = make([]byte, fillChunk)
			}
			src := scratch[:n]
			if _, err := f.ReadAt(src, p.start); err != nil || sha256.Sum256(src) != p.digest {
				return errRollingProof
			}
			copied := copy(dst, src[off-p.start:])
			off += int64(copied)
			dst = dst[copied:]
			i++
		}
		return nil
	}
}
