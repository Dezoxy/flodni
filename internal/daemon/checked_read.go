package daemon

import (
	"context"
	"errors"
	"syscall"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/warmup"
)

func readSizedVerified(hash string, id int, size, off int64, dst []byte) bool {
	actual, ok := torr.PeekTorrent(hash).CachedResidentFileLength(id)
	return ok && actual == size && copyVerifiedResident(hash, id, size, off, dst)
}

// The resident reader accepts at most 1 MiB per call. The warmup writer
// discards the entire buffer if any part misses or changes identity.
func copyVerifiedResident(hash string, id int, size, off int64, dst []byte) bool {
	for len(dst) > 0 {
		n := min(len(dst), 1<<20)
		if !torr.ReadVerifiedResident(hash, id, size, off, dst[:n]) {
			return false
		}
		off += int64(n)
		dst = dst[n:]
	}
	return true
}

var (
	readCheckedWindow = (*warmup.DiskWarmupCache).ReadChecked
	checkedResident   = torr.ReadVerifiedResident
	// Engine locks can outlive a FUSE request. Bound those waits and their
	// private block copies independently of the foreground data slots.
	checkedReadSlots = make(chan struct{}, 16)
)

func (h *MkvHandle) checkedCurrent(source subtitleFileKey) bool {
	h.mu.Lock()
	same := !h.forceClosed && h.hash == source.hash && h.fileID == source.fileID && h.size == source.size
	h.mu.Unlock()
	return same && !h.released.Load() && !h.wakeRefused.Load() && !h.ram.Stale()
}

func (h *MkvHandle) readChecked(ctx context.Context, dst []byte, off int64, probe bool, timing *ReadTiming) (int, syscall.Errno) {
	h.mu.Lock()
	source := subtitleFileKey{h.hash, h.fileID, h.size}
	h.mu.Unlock()
	if source.hash == "" || source.fileID <= 0 {
		// A matching RAM hint cannot tell us whether this range has
		// an SSD claim. The next read retries target resolution.
		if off < warmup.FileSize || off+int64(len(dst)) > warmup.TailStart(source.size) {
			return 0, syscall.EIO
		}
		return 0, 0
	}
	if !h.checkedCurrent(source) {
		return 0, syscall.EIO
	}
	key := warmup.FileKey{Hash: source.hash, FileIdx: source.fileID}
	streaming := int64(len(dst)) >= gc().StreamingThreshold
	repair := func(ctx context.Context, start int64, block []byte) error {
		if errno := h.repairChecked(ctx, source, start, block, streaming, probe); errno != 0 {
			return errno
		}
		return nil
	}
	n, disk, err := readCheckedWindow(warmup.DiskWarmup, ctx, key, source.size, off, dst, repair)
	switch {
	case errors.Is(err, errnoBudgetRefused):
		return 0, errnoBudgetRefused
	case errors.Is(err, errnoWakeRefused):
		return 0, errnoWakeRefused
	case ctx.Err() != nil || errors.Is(err, syscall.EINTR):
		return 0, syscall.EINTR
	case err != nil || !h.checkedCurrent(source) || n != 0 && n != len(dst) ||
		disk.Head < 0 || disk.Tail < 0 || disk.Head > n || disk.Tail > n-disk.Head:
		return 0, syscall.EIO
	case n == 0:
		return 0, 0
	}
	h.mu.Lock()
	h.lastLen, h.lastTime = n, timing.StartTime
	h.mu.Unlock()
	timing.BytesRead = n
	timing.UsedCache = n == disk.Head+disk.Tail
	// Use a single latency observation and split only the bytes actually
	// delivered. Full repair blocks can overlap each other or a good window.
	src := srcFetchBlock
	if timing.UsedCache {
		if disk.Head > 0 {
			src, disk.Head = srcWarmupHead, 0
		} else {
			src, disk.Tail = srcWarmupTail, 0
		}
	}
	part := ttffReadParts(ctx, h.path, src, time.Since(timing.StartTime), n, off, stallRoleOf(h, probe), &disk)
	part.stage(ctx)
	deliveryPart{session: part.session, src: srcWarmupHead, n: disk.Head}.stage(ctx)
	deliveryPart{session: part.session, src: srcWarmupTail, n: disk.Tail}.stage(ctx)
	if !timing.UsedCache {
		// Repairs bypass read-ahead, so they cannot prove a paced cache miss.
		globalCleanupManager.UpdateOffset(h.path, off, n)
	}
	return n, 0
}

// A timed-out worker may finish later. It never owns caller memory, and
// retains its admission until the last engine operation has actually left.
func (h *MkvHandle) repairChecked(ctx context.Context, source subtitleFileKey, off int64, dst []byte, streaming, probe bool) syscall.Errno {
	n := len(dst)
	if n == 0 || n > 1<<20 || off < 0 || off > source.size-int64(n) {
		return syscall.EIO
	}
	select {
	case checkedReadSlots <- struct{}{}:
	case <-ctx.Done():
		return syscall.EINTR
	}
	type result struct {
		data  []byte
		errno syscall.Errno
	}
	// Resume a paused handle here. Even a nil owner is final for this
	// worker, which may outlive both its request and a fresh Open.
	owner := sessionForRequest(ctx, h.path)
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, n)
		errno := h.fetchChecked(ctx, source, off, buf, streaming, probe, owner)
		<-checkedReadSlots
		done <- result{buf, errno}
	}()
	select {
	case <-ctx.Done():
		return syscall.EINTR
	case r := <-done:
		if ctx.Err() != nil {
			return syscall.EINTR
		}
		if r.errno != 0 {
			return r.errno
		}
		if !h.checkedCurrent(source) {
			return syscall.EIO
		}
		copy(dst, r.data)
		return 0
	}
}

func (h *MkvHandle) fetchChecked(ctx context.Context, source subtitleFileKey, off int64, dst []byte, streaming, probe bool, owner *TTFFSession) syscall.Errno {
	if ctx.Err() != nil || !h.checkedCurrent(source) {
		return syscall.EIO
	}
	if checkedResident(source.hash, source.fileID, source.size, off, dst) {
		return 0
	}
	if ctx.Err() != nil || !h.checkedCurrent(source) || nativeBridge == nil {
		return syscall.EIO
	}
	if activity := beginSubtitlePassForeground(); activity != nil {
		defer activity.leave()
	}
	if errno := h.budgetGate(ctx, off, len(dst)); errno != 0 {
		return errno
	}
	if !h.hasSlot.Load() {
		if errno := acquireDataSlot(ctx, nil); errno != 0 {
			return errno
		}
		defer func() { <-masterDataSemaphore }()
	}
	if !streaming {
		rateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := globalRateLimiter.Acquire(rateCtx); err != nil {
			return syscall.EIO
		}
	}
	if ctx.Err() != nil || !h.checkedCurrent(source) {
		return syscall.EIO
	}
	if h.cold != nil {
		if errno := h.wakeColdRead(ctx, source.hash, source.fileID); errno != 0 {
			return errno
		}
	} else if !torrentLive(source.hash) {
		if errno := h.wakeColdTarget(ctx, source.hash, source.fileID); errno != 0 {
			return errno
		}
	}
	if ctx.Err() != nil || !h.checkedCurrent(source) {
		return syscall.EIO
	}
	wait := h.beginRedialWait(ctx, source, probe)
	n, err := fetchDemand(torr.WithVerifiedDemand(ctx), demandDirect, 0, source, off, dst)
	wait.end()
	if ctx.Err() != nil {
		if owner != nil && !owner.closed.Load() && h.checkedCurrent(source) && liveReadTimedOut(ctx, n, err) {
			owner.recordReadFailure(ctx, failReasonTimeout)
		}
		return syscall.EINTR
	}
	// Count an exhausted demand once for the play. A stale target, caller
	// cancellation, setup timeout or missing local proof says nothing about
	// delivery. This does not change the session's swarm verdict.
	if err != nil || n != len(dst) {
		if h.checkedCurrent(source) && !errors.Is(err, context.Canceled) && !errors.Is(err, torr.ErrProbeFile) &&
			(!errors.Is(err, context.DeadlineExceeded) || errors.Is(err, native.ErrLiveReadTimeout)) {
			if owner != nil && !owner.closed.Load() {
				owner.notePlayFailure(ctx)
			}
		}
		return syscall.EIO
	}
	// Demand may have filled the file while its pieces were being retired.
	// Only a final exact copy under the verified piece locks can be sealed.
	if !h.checkedCurrent(source) ||
		!checkedResident(source.hash, source.fileID, source.size, off, dst) {
		return syscall.EIO
	}
	return 0
}
