package warmup

import (
	"bytes"
	"context"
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
	if err := d.sealWindowWithPermit(context.Background(), key, size, tail, media, off, verified, held); err != nil {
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

// Only the first in-place write can continue a verified prefix. Catch-up
// replaces the inode and drops its fragment before sealing the new bytes.
func (d *DiskWarmupCache) fillFragment(req FillRequest, path string, tail bool, gen int64) *checkFragment {
	f := d.fragments[path]
	if req.Trigger == TriggerCatchup || f == nil || f.generation != gen {
		return nil
	}
	w, err := d.checkWindow(req.Key, req.FileSize, tail)
	if err != nil || !bytes.Equal(f.header, w.header) || !d.currentWindow(path, f.file) {
		return nil
	}
	return f
}

// Under tailMu, mirror the fill's write boundaries. Only writes that finish
// a proven block stage a companion. A second publication must also fit the
// first one's net growth. Later replacements have the same peak.
func (d *DiskWarmupCache) checksForGaps(req FillRequest, path string, tail bool, length int64, gaps []tailSpan) (growth, peak int64) {
	for i, gap := range gaps {
		for off := gap.start; off < gap.end; {
			end := off + d.fillLength(off, gap.end-off)
			base := off / checkBlockSize * checkBlockSize
			if off != base {
				var prefix *checkFragment
				if i == 0 {
					prefix = d.fillFragment(req, path, tail, d.removals.Load())
				}
				if prefix == nil || prefix.next != off {
					base += checkBlockSize // skip the unproven partial block
				}
			}
			if base < length && min(base+checkBlockSize, length) <= end {
				if peak != 0 {
					return growth, peak + growth
				}
				peak = checksFootprint(length)
				growth = max(0, peak-d.ledger[path+checksSuffix])
			}
			off = end
		}
	}
	return growth, peak
}

// The head finishes first, so only its net growth overlaps a tail stage.
func (d *DiskWarmupCache) fillChecksPeak(req FillRequest, hpath, tpath string, have, head, tail int64) int64 {
	growth, headPeak := d.checksForGaps(req, hpath, false, head, []tailSpan{{have, head}})
	_, tailPeak := d.checksForGaps(req, tpath, true, tail, d.tailGaps(tpath, tail))
	return max(headPeak, growth+tailPeak)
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
