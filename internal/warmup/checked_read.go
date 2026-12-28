package warmup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"sort"
	"sync/atomic"
	"syscall"
)

// ChecksEnabled reports the startup choice. Only index caches enable it.
func (d *DiskWarmupCache) ChecksEnabled() bool { return d != nil && d.verifyBlocks }

// A cancelled disk syscall may remain stuck. Reserve its slot before
// launching, and retain it until the work actually finishes. Never lend
// these workers the caller's destination or invoke the repair callback here.
var checkedSlots = make(chan struct{}, 32)

func checkedIO(ctx context.Context, work func() error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case checkedSlots <- struct{}{}:
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-checkedSlots }()
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- work()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// CheckedOrigins counts bytes delivered from each checked window. The
// remainder of a successful read came from the verified repair callback.
type CheckedOrigins struct{ Head, Tail int }

// ReadChecked returns a miss only for an unclaimed request. On any claim,
// all returned bytes must come from checked blocks or fresh verified copies.
// The synchronous repair callback must observe ctx and fill the entire slice.
func (d *DiskWarmupCache) ReadChecked(ctx context.Context, key FileKey, size, off int64, dst []byte, repair func(context.Context, int64, []byte) error) (n int, disk CheckedOrigins, err error) {
	if !d.ChecksEnabled() || len(dst) == 0 {
		return 0, CheckedOrigins{}, nil
	}
	defer func() {
		if err != nil {
			clear(dst)
		}
	}()
	if err := ctx.Err(); err != nil {
		return 0, CheckedOrigins{}, err
	}
	if size <= 0 || off < 0 || off > size-int64(len(dst)) {
		return 0, CheckedOrigins{}, os.ErrInvalid
	}
	end := off + int64(len(dst))
	if off >= FileSize && end <= TailStart(size) {
		return 0, CheckedOrigins{}, nil
	}
	r := &checkedRequest{d: d, key: key, size: size, end: end, gen: d.writeGeneration()}

	for n < len(dst) {
		at := off + int64(n)
		var part checkedPart
		err = checkedIO(ctx, func() error {
			if at == off {
				if err := r.claims(at); err != nil {
					return err
				}
			}
			if r.head == nil && r.tail == nil {
				return nil
			}
			part = r.next(at)
			return r.current()
		})
		if err != nil {
			return 0, CheckedOrigins{}, err
		}
		if err := ctx.Err(); err != nil {
			return 0, CheckedOrigins{}, err
		}
		if part.length == 0 {
			return 0, CheckedOrigins{}, nil
		}
		fromDisk := part.data != nil
		if !fromDisk {
			if err := r.repairPart(ctx, &part, repair); err != nil {
				return 0, CheckedOrigins{}, err
			}
		}
		copied := copy(dst[n:], part.data[at-part.base:])
		if fromDisk {
			if part.window == r.tail {
				disk.Tail += copied
			} else {
				disk.Head += copied
			}
		}
		n += copied
	}
	if d.writeGeneration() != r.gen {
		if err := checkedIO(ctx, r.current); err != nil {
			return 0, CheckedOrigins{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, CheckedOrigins{}, err
	}
	if disk.Head+disk.Tail > 0 {
		d.noteRead(key.Hash, key.FileIdx)
	}
	return n, disk, nil
}

type checkedRequest struct {
	d              *DiskWarmupCache
	key            FileKey
	size, end, gen int64
	head, tail     *claimedWindow
}

type claimedWindow struct {
	checkWindow
	start, limit int64 // absolute offset and end of possible coverage
	file         os.FileInfo
	tr           *tailRange
	trackedSize  int64
}

type checkedPart struct {
	proof        os.FileInfo
	window       *claimedWindow
	base, length int64 // absolute block offset and length
	data         []byte
}

// Claims are independent of proof. A truncated head may still have a
// previously observed extent. Tail coverage can be sparse or legacy-aligned.
func (r *checkedRequest) claims(off int64) error {
	d := r.d
	if off < FileSize {
		w, err := d.checkWindow(r.key, r.size, false)
		if err != nil {
			return err
		}
		fi, err := d.statCacheFile(w.path)
		if err != nil && !os.IsNotExist(err) {
			return errInvalidChecks
		}
		var limit int64
		if fi != nil {
			limit = fi.Size()
		}
		if cached, ok := d.sizeCache.Load(w.path); ok {
			limit = max(limit, cached.(sizeEntry).size)
		}
		if off < limit {
			r.head = &claimedWindow{checkWindow: w, limit: min(limit, w.length), file: fi}
		}
	}
	if r.end <= TailStart(r.size) {
		return nil
	}
	w, err := d.checkWindow(r.key, r.size, true)
	if err != nil {
		return err
	}
	v, ok := d.tailCoverage.Load(w.path)
	if !ok {
		return nil
	}
	tr := v.(*tailRange)
	start := r.size - w.length
	if !tr.intersects(off-start, r.end-start, r.size) {
		return nil
	}
	fi, err := d.statCacheFile(w.path)
	if err != nil && !os.IsNotExist(err) {
		return errInvalidChecks
	}
	r.tail = &claimedWindow{checkWindow: w, start: start, limit: r.size, file: fi, tr: tr, trackedSize: tr.fileSize()}
	return nil
}

func (tr *tailRange) intersects(first, last, size int64) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.size != size {
		return len(tr.ranges) != 0
	}
	i := sort.Search(len(tr.ranges), func(i int) bool { return tr.ranges[i].end > first })
	return i < len(tr.ranges) && tr.ranges[i].start < last
}

func (w *claimedWindow) currentFile(d *DiskWarmupCache, gen int64) (os.FileInfo, error) {
	current, err := d.statCacheFile(w.path)
	if err != nil || !singleCheckFile(current) || !os.SameFile(w.file, current) {
		return nil, errInvalidChecks
	}
	// A removal elsewhere invalidates publication, not verified
	// bytes from a window that stayed in place and unchanged.
	if d.writeGeneration() != gen && !sameCheckedVersion(w.file, current) {
		return nil, errInvalidChecks
	}
	return current, nil
}

func (r *checkedRequest) current() error {
	for _, w := range []*claimedWindow{r.head, r.tail} {
		if w == nil {
			continue
		}
		if w.file != nil {
			if _, err := w.currentFile(r.d, r.gen); err != nil {
				return err
			}
		} else if r.d.writeGeneration() != r.gen || !r.d.cacheFileMissing(w.path) {
			return errInvalidChecks
		}
		if w.tr != nil {
			tr, ok := r.d.tailCoverage.Load(w.path)
			start, _ := w.tr.windowFor(r.size)
			if !ok || tr != w.tr || start != w.start || w.tr.fileSize() != w.trackedSize {
				return errInvalidChecks
			}
		}
	}
	return nil
}

func (p checkedPart) occupied(size int64) bool {
	w := p.window
	if w == nil || w.file == nil || w.file.Size() > w.length || p.base-w.start+p.length > w.file.Size() {
		return false
	}
	if w.tr == nil {
		return true
	}
	rel, ok := w.tr.candidateRange(size, p.base, p.base+p.length)
	return ok && rel == p.base-w.start
}

// Prefer either intact window over a source request. If only a portion of
// the request is claimed, require a verified source for intervening gaps.
func (r *checkedRequest) next(at int64) checkedPart {
	var missing checkedPart
	end := r.end
	for _, w := range []*claimedWindow{r.head, r.tail} {
		if w == nil || at >= w.limit {
			continue
		}
		if at < w.start {
			end = min(end, w.start)
			continue
		}
		rel := (at - w.start) / checkBlockSize * checkBlockSize
		p := checkedPart{window: w, base: w.start + rel, length: min(checkBlockSize, w.length-rel)}
		if missing.window == nil {
			missing = p
		}
		if !p.occupied(r.size) {
			continue
		}
		// If neither copy verifies, prefer the block we can repair in
		// place over a partial or oversized overlapping window.
		if !missing.occupied(r.size) {
			missing = p
		}
		if data := w.payload(r.d, r.gen, rel, p.length); data != nil {
			p.data = data
			return p
		}
	}
	if missing.window != nil {
		missing.proof, _ = r.d.statCacheFile(missing.window.path + checksSuffix)
		return missing
	}
	return checkedPart{base: at, length: min(checkBlockSize, end-at)}
}

// Never memoize validation alone. A hit returns the same immutable bytes
// that passed SHA-256, with a freshly loaded, bound proof for this block.
type checkedMemo struct {
	entries                          [16]atomic.Pointer[checkedPayload]
	next                             atomic.Uint64
	unpersisted                      atomic.Uint64 // occupied blocks served from the source without durable repair
	failures                         [repairReasonCount]atomic.Uint64
	attempts, saved, failed, skipped atomic.Uint64
	writeAt                          func(*os.File, []byte, int64) (int, error) // per-cache fault injection
}

type checkedPayload struct {
	gen, rel    int64
	header      []byte
	file, proof os.FileInfo
	digest      [sha256.Size]byte
	data        []byte
}

func sameCheckedVersion(a, b os.FileInfo) bool {
	return singleCheckFile(a) && singleCheckFile(b) && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime() &&
		a.Sys().(*syscall.Stat_t).Ctim == b.Sys().(*syscall.Stat_t).Ctim
}

func (w *claimedWindow) payload(d *DiskWarmupCache, gen, rel, length int64) []byte {
	// Another reader may have repaired a different block in place. Use
	// the current version for this read only. Keep the write pin intact.
	file, err := w.currentFile(d, gen)
	if err != nil || file.Size() > w.length || file.Size() < rel+length {
		return nil
	}
	proof, err := d.statCacheFile(w.path + checksSuffix)
	if err != nil {
		return nil
	}
	raw, err := w.load(d)
	if err != nil {
		return nil
	}
	digest := [sha256.Size]byte(checkSlot(raw, rel))
	if digest == [sha256.Size]byte{} {
		return nil
	}
	memo := &d.checked
	for i := range memo.entries {
		e := memo.entries[i].Load()
		if e != nil && e.gen == gen && e.rel == rel && e.digest == digest && bytes.Equal(e.header, w.header) && sameCheckedVersion(e.file, file) && sameCheckedVersion(e.proof, proof) {
			return e.data
		}
	}
	data := make([]byte, length)
	if w.readBlock(d, rel, data, digest[:], gen, file) != nil {
		return nil
	}
	entry := &checkedPayload{gen, rel, w.header, file, proof, digest, data}
	memo.entries[memo.next.Add(1)%uint64(len(memo.entries))].Store(entry)
	return data
}
