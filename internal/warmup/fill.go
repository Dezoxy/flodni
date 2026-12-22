package warmup

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Dezoxy fork: the fill primitive of Readiness step 2 (warm on add). It completes one
// media file's head and tail windows from a torrent the engine already has, in chunks,
// and writes only verified bytes. Its only caller is the warmer
// (internal/warmer): warm on add, off by default, and catch-up (Readiness step 3),
// which asks for room first (RoomOnly) and is fed by the daemon's passes
// (warm_catchup.go).
//
// Why not WriteChunk or fillIndexTail: WriteChunk is asynchronous and drops silently,
// and creates the head under EvictAny; fillIndexTail allocates a whole window, holds no
// reader so the torrent can expire while it waits, and needs the whole window verified
// in the engine's RAM cache at once.

const (
	// TriggerWarmAdd identifies evictions made for warm on add.
	TriggerWarmAdd = "warm_add"
	// TriggerCatchup identifies evictions made for catch-up.
	TriggerCatchup = "catchup"
)

const (
	// fillChunk is the most one fetch holds: neither window is ever allocated whole.
	fillChunk       = 4 << 20
	fillStagePrefix = ".warmup-fill-"
)

// How long one chunk and one file may take. Vars so tests don't wait them out.
var (
	fillChunkTimeout = 60 * time.Second
	fillFileTimeout  = 10 * time.Minute
)

// PiecesVerified, if set, reports how many of the pieces under [off, off+n) of a file
// have passed their checksum, and how many there are. The fill compares it before and
// after a chunk: a piece that was not complete and is now came from the swarm, because
// the engine's piece storage is RAM only. Wired at startup beside RangeVerified; nil
// leaves DeliveredPieces at zero.
var PiecesVerified func(hash string, fileID int, off, n int64) (verified, total int)

var (
	// ErrNoRoom means the quota has no room for the windows and the policy forbids
	// evicting enough, or another writer used the available room during a rolling fill.
	ErrNoRoom = errors.New("warmup fill: no room in the cache")
	// ErrStopped means the Stop func asked the fill to end. What it wrote stays.
	ErrStopped = errors.New("warmup fill: stopped")
	// ErrEvicted means a window this fill wrote is gone or was refused: quota
	// eviction, RemoveHash, the reaper dropping a small head, or a write the cache
	// declined. It never re-creates the file, and it is not proof of a quota eviction.
	ErrEvicted = errors.New("warmup fill: evicted while filling")
	// ErrCacheDir means the cache directory is gone or not writable, found before any
	// byte was fetched: a fill would download windows it cannot store.
	ErrCacheDir = errors.New("warmup fill: cache directory missing or not writable")
	// ErrTimeout means a chunk or the file did not verify in time. It wraps the last
	// error of the reader that drove the download, if there was one.
	ErrTimeout = errors.New("warmup fill: timed out")
	// ErrNotWired means the fill lacks a verification, RAM copy or fetch hook.
	ErrNotWired = errors.New("warmup fill: verification or fetch not wired")
)

// FillRequest names the file to fill and how the fill may make room.
type FillRequest struct {
	Key      FileKey
	FileSize int64
	Policy   EvictPolicy // EvictNeverPlayed or EvictNone; EvictAny (the zero value) is refused
	Trigger  string      // trigger of the evictions made; empty means TriggerWarmAdd
	// Protect, if set, names files the room check must not evict, such as files in
	// flight and the other files of the add being warmed. It runs under the cache's
	// quota lock and tailMu, like IsPlayed: memory only, never blocking, never calling
	// back into the cache (a cache writer would deadlock).
	Protect func(FileKey) bool
	// Stop, if set, is polled before each chunk and while one waits for its pieces:
	// true ends the fill with ErrStopped. A reader already blocked in a fetch (up to
	// 8 s) finishes first, so the latency is up to one fetch.
	Stop func() bool
	// RoomOnly returns after the already-warm check and the room check, before any
	// fetch or request: nil when there is room, AlreadyWarm in the result when both
	// windows are complete, ErrNoRoom when there is none. It is catch-up's pre-flight,
	// so a torrent is woken only for a file that can be filled. The check considers
	// eligible victims without evicting them or reserving room.
	RoomOnly bool
}

// FillResult is what one call did, also when it returned an error.
type FillResult struct {
	HeadBytes int64 // bytes this call wrote to the head
	TailBytes int64 // bytes this call wrote to the tail
	// DeliveredPieces counts pieces that were not complete before their chunk was
	// requested and were after: the swarm delivered them just now. It is a lower bound:
	// pieces the cache prefetches past a chunk are not counted, and a chunk that timed
	// out counts nothing. Pieces the engine
	// already held do not count.
	DeliveredPieces int
	AlreadyWarm     bool // both windows were complete; nothing was fetched
	Evicted         int  // files evicted to make room
}

// FillWindows completes the head window (up to min(FileSize, req.FileSize) from offset
// 0) and the tail window of one file. It returns AlreadyWarm without fetching when both
// are complete. Otherwise it checks room first, for every missing byte of both windows
// before any fetch. A rolling catch-up fill stages every missing range on disk
// before it can evict anything. For each chunk it asks for the pieces, reads
// through TailFetch to drive the download and keep the torrent alive, waits for
// RangeVerified and copies the completed bytes under the engine's piece locks
// before writing. It never uses WriteChunk's
// EvictAny and never fires OnWarmupStateChange. It adds no peer discovery: it reads a
// torrent the engine already has (hard rule 3).
//
// The initial room check can lose capacity to another writer during a fetch. A
// rolling catch-up write checks the quota again without evicting extra files.
func (d *DiskWarmupCache) FillWindows(req FillRequest) (FillResult, error) {
	var res FillResult
	verify, fetch, request, pieces := RangeVerified, TailFetch, RequestPieces, PiecesVerified
	if d == nil || verify == nil || fetch == nil || !d.hasVerifiedSource() {
		return res, ErrNotWired
	}
	if req.Key.Hash == "" {
		return res, errors.New("warmup fill: empty hash")
	}
	if req.Policy != EvictNone && req.Policy != EvictNeverPlayed {
		return res, fmt.Errorf("warmup fill: unsupported eviction policy %d", req.Policy)
	}
	if req.FileSize <= 0 {
		return res, errors.New("warmup fill: file size must be positive")
	}
	gen := d.writeGeneration()
	stopped := func() bool { return req.Stop != nil && req.Stop() }
	if stopped() {
		return res, ErrStopped
	}

	hash, id := req.Key.Hash, req.Key.FileIdx
	hpath, tpath := d.filePath(hash, id), d.tailPath(hash, id)
	headTarget := min(FileSize, req.FileSize)
	tailStart, tailLen := d.tailWindow(tpath, req.FileSize)

	headHave := d.headSize(hpath)
	if headHave >= headTarget && d.TailReady(hash, id) {
		res.AlreadyWarm = true
		return res, nil
	}

	if d.allocation != nil && !d.allocation.Snapshot().Available {
		return res, ErrCacheDir
	}
	if err := d.checkFillDirectory(); err != nil {
		return res, fmt.Errorf("%w: %v", ErrCacheDir, err)
	}

	catchup := req.Trigger == TriggerCatchup
	if catchup && (d.indexDir == "" || d.indexDir != d.dir) {
		return res, ErrCacheDir
	}
	rolling := catchup && req.Policy == EvictNeverPlayed
	missing := func() int64 {
		have := d.headSize(hpath)
		var checks int64
		if d.verifyBlocks {
			checks = d.fillChecksPeak(req, hpath, tpath, have, headTarget, tailLen)
		}
		if catchup || d.verifyBlocks {
			return checks + max(0, fillBlockEnd(headTarget)-fillBlockEnd(have)) + d.tailBlockGrowth(tpath, 0, tailLen)
		}
		bytes := max(0, headTarget-have)
		for _, g := range d.tailGaps(tpath, tailLen) {
			bytes += g.end - g.start
		}
		return bytes
	}
	trigger := req.Trigger
	if trigger == "" {
		trigger = TriggerWarmAdd
	}
	var tailBefore any
	roomCheck := func(checkOnly bool) error {
		d.mu.Lock()
		d.tailMu.Lock()
		if rolling && !checkOnly {
			// Settle the backlog before choosing victims. Poll Stop outside
			// both locks. If new writes keep pace with a batch, defer the fill.
			for len(d.pendingAlloc) > 0 {
				before := len(d.pendingAlloc)
				err := d.settleAllocations(64)
				d.tailMu.Unlock()
				d.mu.Unlock()
				if err != nil {
					return err
				}
				if stopped() {
					return ErrStopped
				}
				d.mu.Lock()
				d.tailMu.Lock()
				if len(d.pendingAlloc) >= before {
					d.tailMu.Unlock()
					d.mu.Unlock()
					return ErrNoRoom
				}
			}
			tailNow, _ := d.tailCoverage.Load(tpath)
			if d.headSize(hpath) < headHave || (tailBefore != nil && tailBefore != tailNow) {
				d.tailMu.Unlock()
				d.mu.Unlock()
				return ErrEvicted
			}
		}
		// A tail writer can close the last gap, so size and admit under
		// the same locks. Otherwise a stale estimate can evict a whole file.
		if gen != d.writeGeneration() {
			d.tailMu.Unlock()
			d.mu.Unlock()
			return ErrEvicted
		}
		needed := missing()
		if rolling {
			needed += d.fillAllocExtra[hpath] + d.fillAllocExtra[tpath]
		}
		var evicted []Eviction
		room := catchup && needed == 0
		if !room {
			evicted, room = d.enforceQuotaBothLocked(needed, evictOpts{
				policy: req.Policy, exclude: req.Key, protect: req.Protect, trigger: trigger, checkOnly: checkOnly})
			next := d.writeGeneration()
			if room && len(evicted) > 0 && next != gen {
				// Both locks exclude other removals. Carry only the current
				// prefixes of this fill's excluded key across its own
				// evictions. Sealing rechecks identity.
				for _, path := range [...]string{hpath, tpath} {
					if f := d.fillFragment(req, path, path == tpath, gen); f != nil {
						f.generation = next
					}
				}
			}
			gen = next
		}
		d.tailMu.Unlock()
		d.mu.Unlock()
		reportEvictions(evicted) // after the locks: it may write to a database
		res.Evicted += len(evicted)
		if !room {
			return ErrNoRoom
		}
		return nil
	}
	if stopped() {
		return res, ErrStopped
	}
	held := d.allocation != nil && req.Policy == EvictNeverPlayed
	peak := fillAllocationPeak(headTarget, tailLen, held, rolling)
	if d.verifyBlocks {
		// Hold both proofs and a staged replacement through publication.
		// Size independently of current gaps, which can change during fetch.
		head, tail := checksFootprint(headTarget), checksFootprint(tailLen)
		if peak < 0 || head == 0 || tail == 0 {
			return res, ErrNoRoom
		}
		peak += head + tail + max(head, tail) + 3*allocationMetadata
	}
	if !d.allocation.canFitMedia(peak) {
		return res, ErrNoRoom
	}
	if held && !rolling && !req.RoomOnly {
		finish, ok := d.allocation.reserve(peak, true)
		if !ok {
			return res, ErrNoRoom
		}
		defer finish(false)
	}
	// A fill can spend minutes fetching admitted growth before it shows up
	// in the ledger. Pin the quota against shrink through its last write.
	if !req.RoomOnly && d.allocation != nil {
		d.mu.Lock()
		d.activeFills++
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			d.activeFills--
			d.mu.Unlock()
		}()
	}
	if err := roomCheck(req.RoomOnly || catchup); err != nil {
		return res, err
	}
	if req.RoomOnly {
		return res, nil
	}

	write := d.writeWindow
	if held {
		write = d.writeWindowReserved
	}
	var writeErr error
	if catchup {
		write = func(path string, ch *cachedHandle, data []byte, off int64, spans []tailSpan) (*cachedHandle, int, error) {
			var n int
			ch, n, writeErr = d.stageFillWrite(path, ch, data, off, spans, held)
			return ch, n, writeErr
		}
	}

	fileDeadline := time.Now().Add(fillFileTimeout)
	buf := make([]byte, fillChunk)

	// get leaves the verified bytes of [off, off+n) of the file in buf[:n].
	get := func(off, n int64) error {
		var before int
		if pieces != nil {
			before, _ = pieces(hash, id, off, n)
		}
		deadline := time.Now().Add(fillChunkTimeout)
		if fileDeadline.Before(deadline) {
			deadline = fileDeadline
		}
		counted := pieces == nil
		var lastErr error
		for {
			if stopped() {
				return ErrStopped
			}
			if time.Now().After(deadline) {
				if lastErr != nil {
					return fmt.Errorf("%w: %v", ErrTimeout, lastErr)
				}
				return ErrTimeout
			}
			if !verify(hash, id, off, n) {
				// Ask for whole pieces only while some are missing: a request on a
				// piece the engine holds raises a priority nothing clears.
				if request != nil {
					request(hash, id, off, n)
				}
				// A reader drives the download and keeps the torrent from expiring.
				if stopped() {
					return ErrStopped
				}
				_, lastErr = fetch(hash, id, off, buf[:n])
				if stopped() {
					return ErrStopped
				}
				if !verify(hash, id, off, n) {
					// Closing that reader clears the priorities the cache set under it,
					// the request included: ask again.
					if request != nil {
						request(hash, id, off, n)
					}
					time.Sleep(verifyPollInterval)
					continue
				}
			}
			if !counted {
				if after, _ := pieces(hash, id, off, n); after > before {
					res.DeliveredPieces += after - before
				}
				counted = true
			}
			// A responsive fetch may span a failure and repair. Only the
			// resident copy ties these bytes to the successful hash.
			if stopped() {
				return ErrStopped
			}
			if d.copyVerified(hash, id, req.FileSize, off, buf[:n]) {
				return nil
			}
			time.Sleep(verifyPollInterval)
		}
	}

	// A later chunk can time out even after the first one has verified.
	// Keep the old files until both windows can be served without the swarm.
	if rolling {
		tailBefore, _ = d.tailCoverage.Load(tpath)
		if headTarget > math.MaxInt64-tailLen {
			return res, ErrNoRoom
		}
		finish, ok := d.allocation.reserve(peak, true)
		if !ok {
			return res, ErrNoRoom
		}
		scratch, scratchPath, err := d.createStage()
		if err != nil {
			finish(true)
			return res, err
		}
		defer func() {
			_ = scratch.Close()
			// The lease includes final windows and the most recent sidecar.
			// Keep it pending until the filesystem's delayed writes settle.
			finish(false)
		}()
		// Keep only the descriptor so cancellation and a crash both free the space.
		if err := d.removeCacheFile(scratchPath); err != nil {
			return res, err
		}
		get, err = stageRollingWindows(scratch, buf, get, headHave, headTarget, tailStart, d.tailGaps(tpath, tailLen), d.verifyBlocks)
		if err != nil {
			return res, err
		}
		if stopped() {
			return res, ErrStopped
		}
		if err := roomCheck(false); err != nil {
			return res, err
		}
	}

	// Head: from what is on disk upward. The size is re-read each loop, so a scan fill
	// that ran meanwhile is skipped over, and a size below what this fill wrote means
	// the file was evicted: it is never re-created.
	var headWrote int64
	for {
		if stopped() {
			return res, ErrStopped
		}
		size := d.headSize(hpath)
		if size < headWrote {
			return res, ErrEvicted
		}
		if size >= headTarget {
			break
		}
		n := d.fillLength(size, headTarget-size)
		if err := get(size, n); err != nil {
			return res, err
		}
		if stopped() {
			return res, ErrStopped
		}
		d.tailMu.Lock()
		if gen != d.writeGeneration() {
			d.tailMu.Unlock()
			return res, ErrEvicted
		}
		if rolling && d.headSize(hpath) != size {
			d.tailMu.Unlock()
			continue // re-read the remaining range after a concurrent write
		}
		d.writeHeadWith(hpath, size, buf[:n], write, held, req.Key, req.FileSize)
		d.tailMu.Unlock()
		if writeErr != nil {
			return res, writeErr
		}
		if d.headSize(hpath) < size+n { // evicted or refused between the check and the write
			return res, ErrEvicted
		}
		headWrote = size + n
		res.HeadBytes += n
	}

	// Tail: over the spans no write has covered yet, with the same rule: coverage below
	// what this fill wrote means the file was evicted. Before its first write the tail
	// has no floor, so the head stands in: removal takes a unit's head and tail
	// together, and a head that went while the tail waited means the unit went. Stat,
	// not headSize: a stale size entry can outlive the file.
	headGone := func() bool {
		fi, err := d.statCacheFile(hpath)
		return err != nil || fi.Size() < headTarget
	}
	var tailFloor int64
	for {
		if stopped() {
			return res, ErrStopped
		}
		covered, _ := d.tailCovered(tpath)
		if covered < tailFloor || headGone() {
			return res, ErrEvicted
		}
		gaps := d.tailGaps(tpath, tailLen)
		if len(gaps) == 0 {
			break
		}
		rel := gaps[0].start
		n := d.fillLength(rel, gaps[0].end-rel)
		if err := get(tailStart+rel, n); err != nil {
			return res, err
		}
		if stopped() {
			return res, ErrStopped
		}
		// The wait can be long: check again before a write that would re-create it.
		d.tailMu.Lock()
		if covered, _ := d.tailCovered(tpath); gen != d.writeGeneration() || covered < tailFloor || headGone() {
			d.tailMu.Unlock()
			return res, ErrEvicted
		}
		val, ok := d.tailCoverage.Load(tpath)
		if tailBefore != nil && tailBefore != val {
			d.tailMu.Unlock()
			return res, ErrEvicted
		}
		if !ok || !val.(*tailRange).covers(rel, rel+n) {
			d.writeTailWith(hash, id, buf[:n], tailStart+rel, req.FileSize, write, held)
		}
		d.tailMu.Unlock()
		if writeErr != nil {
			return res, writeErr
		}
		val, ok = d.tailCoverage.Load(tpath)
		if !ok || !val.(*tailRange).covers(rel, rel+n) || headGone() {
			return res, ErrEvicted
		}
		tailFloor, _ = d.tailCovered(tpath)
		res.TailBytes += n
	}
	return res, nil
}

// stageRollingWindows downloads the union of missing media ranges once, even
// when a short file's windows overlap. A scan can fill part of a gap during the
// download. Replay by media offset, never by chunk number or a sequential cursor.
func stageRollingWindows(f *os.File, buf []byte, fetch func(int64, int64) error, headHave, headTarget, tailStart int64, gaps []tailSpan, verifyBlocks bool) (func(int64, int64) error, error) {
	for i := range gaps {
		gaps[i].start += tailStart
		gaps[i].end += tailStart
	}
	staged := &tailRange{ranges: gaps}
	staged.add(headHave, headTarget)
	// Omit the middle of a large file so scratch offsets stay within the
	// size of both windows. The ranges guard against reading sparse holes.
	offset := func(off int64) int64 {
		if off >= tailStart {
			return off - max(0, tailStart-headTarget)
		}
		return off
	}
	var proofs []rollingProof
	for _, span := range staged.ranges {
		for off := span.start; off < span.end; {
			n := min(fillChunk, span.end-off)
			if len(proofs) >= maxRollingProofs {
				return nil, errRollingProof
			}
			if err := fetch(off, n); err != nil {
				return nil, err
			}
			if verifyBlocks {
				start := offset(off)
				proofs = append(proofs, rollingProof{start, start + n, sha256.Sum256(buf[:n])})
			}
			if _, err := f.WriteAt(buf[:n], offset(off)); err != nil {
				return nil, err
			}
			off += n
		}
	}
	// Surface delayed allocation errors before giving up any current window.
	if err := f.Sync(); err != nil {
		return nil, err
	}
	var replay func(int64, []byte) error
	if verifyBlocks {
		replay = checkedReplay(f, proofs)
	}
	return func(off, n int64) error {
		if !staged.covers(off, off+n) {
			return ErrEvicted
		}
		if replay != nil {
			return replay(offset(off), buf[:n])
		}
		_, err := f.ReadAt(buf[:n], offset(off))
		return err
	}, nil
}

// A windowWriter runs under tailMu and returns the handle that owns the written bytes.
type windowWriter func(path string, ch *cachedHandle, data []byte, off int64, spans []tailSpan) (*cachedHandle, int, error)

func (d *DiskWarmupCache) writeWindow(path string, ch *cachedHandle, data []byte, off int64, spans []tailSpan) (*cachedHandle, int, error) {
	finish, ok := d.allocation.reserve(int64(len(data))+tailPage-1, true)
	if !ok {
		return ch, 0, ErrNoRoom
	}
	ch, n, err := d.writeWindowReserved(path, ch, data, off, spans)
	finish(n == 0 && err == nil)
	return ch, n, err
}

func (d *DiskWarmupCache) writeWindowReserved(path string, ch *cachedHandle, data []byte, off int64, _ []tailSpan) (*cachedHandle, int, error) {
	if d.verifyBlocks {
		// Check the open descriptor immediately before touching existing
		// media. A hard link may have appeared since the handle was cached.
		fi, err := ch.f.Stat()
		if err != nil || !d.currentWindow(path, fi) {
			return ch, 0, os.ErrInvalid
		}
	}
	n, err := ch.f.WriteAt(data, off)
	if n > 0 {
		d.markAllocationPending(path)
		delete(d.fillAllocExtra, path)
	}
	return ch, n, err
}

func (d *DiskWarmupCache) markAllocationPending(path string) {
	if d.pendingAlloc == nil {
		d.pendingAlloc = make(map[string]struct{})
	}
	d.pendingAlloc[path] = struct{}{}
}

// refreshAllocation settles delayed allocation from ordinary writes before a catch-up
// commit. A quota walk can record the pre-writeback block count, so paths remain pending
// even when that walk replaces the ledger.
func (d *DiskWarmupCache) refreshAllocation(path string) error {
	f, err := d.openCacheFile(path, os.O_RDONLY, 0)
	if os.IsNotExist(err) {
		d.debit(path)
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	d.credit(path, allocatedBytes(fi))
	delete(d.pendingAlloc, path)
	return nil
}

// settleAllocations refreshes up to limit ordinary writes under tailMu.
func (d *DiskWarmupCache) settleAllocations(limit int) error {
	for pending := range d.pendingAlloc {
		if err := d.refreshAllocation(pending); err != nil {
			return fmt.Errorf("warmup fill: settle cache allocation: %w", err)
		}
		limit--
		if limit == 0 {
			break
		}
	}
	return nil
}

// stageFillWrite keeps the live inode and its coverage intact until a synced sibling
// file proves that its allocation fits. Filesystem metadata and delayed allocation can
// make the actual block count differ from the admission estimate.
func (d *DiskWarmupCache) stageFillWrite(path string, ch *cachedHandle, data []byte, off int64, spans []tailSpan, held bool) (*cachedHandle, int, error) {
	if err := d.settleAllocations(len(d.pendingAlloc)); err != nil {
		return ch, 0, err
	}
	fi, err := ch.f.Stat()
	if err != nil {
		return ch, 0, err
	}
	if d.verifyBlocks && !d.currentWindow(path, fi) {
		return ch, 0, os.ErrInvalid
	}
	d.credit(path, allocatedBytes(fi))

	// A refused first write should leave no empty cache window behind.
	committed := false
	if fi.Size() == 0 {
		defer func() {
			if !committed && d.removed(path) {
				d.closeHandle(path)
				extra := d.fillAllocExtra[path]
				d.debit(path)
				d.dropChecks(path)
				if extra > 0 {
					d.fillAllocExtra[path] = extra
				}
				d.sizeCache.Delete(path)
				d.tailCoverage.Delete(path)
			}
		}()
	}

	// A replacement coexists with the old window and any rolling scratch.
	// Charge the complete possible sibling, including alignment overhead.
	peak := max(fi.Size(), FileSize, TailWarmupSize+tailPage-1)
	finish, ok := d.allocation.reserveMedia(peak, held)
	if !ok {
		return ch, 0, ErrNoRoom
	}
	stage, name, err := d.createStage()
	if err != nil {
		finish(true)
		return ch, 0, err
	}
	defer func() {
		if stage != nil {
			closeErr := stage.Close()
			removeErr := d.removeCacheFile(name)
			finish(closeErr == nil && removeErr == nil)
			return
		}
		finish(true) // the published stage was synced before rename
	}()

	// Write ranges in offset order so the allocator can merge adjacent writes.
	copySpan := func(start, end int64) error {
		if end <= start {
			return nil
		}
		_, err := io.CopyN(io.NewOffsetWriter(stage, start), io.NewSectionReader(ch.f, start, end-start), end-start)
		return err
	}
	for _, span := range spans {
		if err := copySpan(span.start, min(span.end, off)); err != nil {
			return ch, 0, err
		}
	}
	if _, err := stage.WriteAt(data, off); err != nil {
		return ch, 0, err
	}
	for _, span := range spans {
		if err := copySpan(max(span.start, off+int64(len(data))), span.end); err != nil {
			return ch, 0, err
		}
	}

	if err := stage.Chmod(fi.Mode().Perm()); err != nil {
		return ch, 0, err
	}
	if err := stage.Sync(); err != nil {
		return ch, 0, err
	}
	newSize, ok := fileAllocated(stage)
	if !ok {
		return ch, 0, errors.New("warmup fill: cannot measure staged allocation")
	}
	available := d.QuotaBytes() - d.TrackedBytes()
	growth := newSize - d.ledger[path]
	if growth > available {
		estimate := fillBlockGrowth(off, off+int64(len(data)), spans)
		if estimate <= available && growth > estimate {
			// Give the next admission the measured excess. The current fill
			// never evicts again after its first chunk was admitted.
			if d.fillAllocExtra == nil {
				d.fillAllocExtra = make(map[string]int64)
			}
			d.fillAllocExtra[path] = growth - estimate
		}
		return ch, 0, ErrNoRoom
	}
	if err := d.renameCacheFile(name, path); err != nil {
		return ch, 0, err
	}

	next := &cachedHandle{f: stage}
	next.lastUsedNano.Store(time.Now().UnixNano())
	d.replaceHandle(path, next)
	delete(d.fragments, path)
	d.credit(path, newSize)
	delete(d.fillAllocExtra, path)
	committed = true
	stage = nil
	return next, len(data), nil
}

func (d *DiskWarmupCache) openFillDirectory() (*os.File, error) {
	root, release, err := d.cacheRoot()
	if err != nil {
		return nil, err
	}
	defer release()
	return root.Open(".")
}

func (d *DiskWarmupCache) checkFillDirectory() error {
	f, err := d.openFillDirectory()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return unix.Faccessat(int(f.Fd()), ".", unix.W_OK, 0)
}

// syncFillDirectory makes the staged rename durable before publishing new tail coverage.
func (d *DiskWarmupCache) syncFillDirectory() bool {
	if d.indexDir == "" || d.indexDir != d.dir {
		return false
	}
	f, err := d.openFillDirectory()
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return f.Sync() == nil
}

// fillBlockEnd rounds a file offset up to the end of its allocation page.
func fillBlockEnd(off int64) int64 { return (off + tailPage - 1) &^ (tailPage - 1) }

// tailBlockGrowth estimates the blocks a tail write adds. An uncovered byte
// range can share blocks with earlier writes, including on both sides of a gap.
func (d *DiskWarmupCache) tailBlockGrowth(path string, start, end int64) int64 {
	if val, ok := d.tailCoverage.Load(path); ok {
		tr := val.(*tailRange)
		tr.mu.Lock()
		defer tr.mu.Unlock()
		return fillBlockGrowth(start, end, tr.ranges)
	}
	return fillBlockGrowth(start, end, nil)
}

func fillBlockGrowth(start, end int64, spans []tailSpan) int64 {
	pos, end := start&^(tailPage-1), fillBlockEnd(end)
	growth := end - pos
	for _, r := range spans {
		if r.start == r.end {
			continue
		}
		first := max(pos, r.start&^(tailPage-1))
		last := min(end, fillBlockEnd(r.end))
		if first < last {
			growth -= last - first
			pos = last
		}
		if pos >= end || first >= end {
			break
		}
	}
	return growth
}

// tailCovered returns the bytes of the tail window written so far, and whether the file
// is tracked at all.
func (d *DiskWarmupCache) tailCovered(tpath string) (int64, bool) {
	val, ok := d.tailCoverage.Load(tpath)
	if !ok {
		return 0, false
	}
	covered, _ := val.(*tailRange).snapshot()
	return covered, true
}

// gaps returns the spans of [0, window) that no write has covered.
func (tr *tailRange) gaps(window int64) []tailSpan {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []tailSpan
	var pos int64
	for _, s := range tr.ranges {
		if s.start >= window {
			break
		}
		if s.start > pos {
			out = append(out, tailSpan{pos, s.start})
		}
		pos = max(pos, s.end)
	}
	if pos < window {
		out = append(out, tailSpan{pos, window})
	}
	return out
}

// tailGaps returns the spans of the tail window, relative to its start, that are not
// written yet.
func (d *DiskWarmupCache) tailGaps(tpath string, window int64) []tailSpan {
	if val, ok := d.tailCoverage.Load(tpath); ok {
		return val.(*tailRange).gaps(window)
	}
	return []tailSpan{{0, window}}
}
