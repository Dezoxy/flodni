package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/mkvfilter"
	"flodni/internal/redact"
	"flodni/internal/warmup"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// subtitleView keeps an open handle's result even if that file's plan is evicted from
// the mount cache. A handle without a resolved torrent uses only its local cache.
type subtitleView struct {
	mount     *subtitleMount
	handleCtx context.Context
	cancel    context.CancelFunc
	local     subtitlePlanCache
	settled   atomic.Pointer[subtitleOutcome]
}

var (
	errSubtitleRangeTimeout  = errors.New("subtitle metadata range timed out")
	errSubtitleBudgetRefused = errors.New("reader budget refused subtitle metadata")
)

func newSubtitleView(mount *subtitleMount) *subtitleView {
	ctx, cancel := context.WithCancel(context.Background())
	return &subtitleView{mount: mount, handleCtx: ctx, cancel: cancel, local: subtitlePlanCache{mountCtx: mount.ctx}}
}

func (h *MkvHandle) cancelSubtitleView() {
	if v := h.subtitleView; v != nil && v.cancel != nil {
		v.cancel()
	}
}

type subtitleSourceRead struct {
	fuse.ReadResult
	key subtitleFileKey
}

func subtitleSourceKey(res fuse.ReadResult) subtitleFileKey {
	if read, ok := res.(subtitleSourceRead); ok {
		return read.key
	}
	return subtitleFileKey{}
}

// sourceReadResult only tags bytes read directly from the resolved engine or SSD.
// The path-keyed RAM cache may still hold data from a previous stub at that path.
func (h *MkvHandle) sourceReadResult(data []byte, key subtitleFileKey) fuse.ReadResult {
	res := fuse.ReadResultData(data)
	if h.subtitleView != nil && key.hash != "" {
		return subtitleSourceRead{res, key}
	}
	return res
}

func (h *MkvHandle) subtitleTarget() subtitleFileKey {
	// An ordinary read can resolve the target late. Snapshot the pair together
	// for projection, then drop the lock before any source I/O.
	if h.subtitleView != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
	}
	return subtitleFileKey{h.hash, h.fileID, h.size}
}

func (h *MkvHandle) presentSubtitleView(ctx context.Context, data []byte, off int64, source subtitleFileKey) syscall.Errno {
	v := h.subtitleView
	projection, err := v.plan(ctx, h, data, off, source)
	if ctx.Err() != nil || v.handleCtx != nil && v.handleCtx.Err() != nil || v.mount != nil && v.mount.ctx.Err() != nil {
		return syscall.EINTR
	}
	if err != nil {
		return syscall.EIO // the bytes' view is unknown: never expose the original on failure
	}
	if projection != nil {
		projection.Apply(data, off)
	}
	return 0
}

func (v *subtitleView) plan(ctx context.Context, h *MkvHandle, data []byte, off int64, source subtitleFileKey) (*mkvfilter.Projection, error) {
	if settled := v.settled.Load(); settled != nil {
		return settled.projection, settled.err
	}
	key := h.subtitleTarget()
	plans := &v.local
	trusted := v.mount != nil && key.hash != ""
	if trusted {
		plans = &v.mount.plans
		if source != key {
			data = nil
		}
	}
	var handleDone <-chan struct{}
	if v.handleCtx != nil {
		handleDone = v.handleCtx.Done()
	}
	result := plans.plan(ctx, handleDone, key, func() (*subtitleOutcome, bool) {
		return v.build(ctx, h, key, data, off, trusted)
	})
	if key.hash != "" && (result.err == nil || errors.Is(result.err, mkvfilter.ErrFormat)) {
		if !v.settled.CompareAndSwap(nil, result) {
			result = v.settled.Load()
		}
	}
	return result.projection, result.err
}

func (v *subtitleView) build(ctx context.Context, h *MkvHandle, key subtitleFileKey, data []byte, off int64, trusted bool) (*subtitleOutcome, bool) {
	base, cancel := context.WithCancel(ctx)
	defer cancel()
	if v.mount != nil {
		stop := context.AfterFunc(v.mount.ctx, cancel)
		defer stop()
	}
	if v.handleCtx != nil {
		stop := context.AfterFunc(v.handleCtx, cancel)
		defer stop()
	}
	probe := subtitleProbe{ctx: base, h: h, hash: key.hash, fileID: key.fileID, sample: data, sampleOff: off, trusted: trusted}
	start := time.Now()
	extended := false
	projection, err := mkvfilter.PlanWithOptions(probe, key.size, mkvfilter.PlanOptions{OnExtendedScan: func() {
		extended = true
		logger.Info("[Subtitles] Extended Matroska scan started")
	}})
	if extended {
		if err != nil {
			logger.Info("[Subtitles] Extended Matroska scan ended", "elapsed_ms", time.Since(start).Milliseconds(), "err", redact.Err(err))
		} else {
			logger.Info("[Subtitles] Extended Matroska scan complete", "elapsed_ms", time.Since(start).Milliseconds())
		}
	} else if err != nil && base.Err() == nil && !errors.Is(err, errSubtitleBudgetRefused) {
		logger.Warn("Could not prepare embedded subtitle view", "file", filepath.Base(h.path), "err", redact.Err(err))
	}
	ownerErr := ctx.Err()
	if ownerErr == nil && v.handleCtx != nil {
		ownerErr = v.handleCtx.Err()
	}
	// Cancellation of the FUSE request or open handle allows a live alias to take over.
	// A range timeout is shared by the current waiters.
	ownerCanceled := ownerErr != nil && base.Err() != nil && errors.Is(err, base.Err())
	return &subtitleOutcome{projection, err}, ownerCanceled
}

// subtitleProbe serves metadata and element headers from the raw response and caches.
// A miss reads the exact range of the resolved torrent file without re-entering the
// FUSE path or controlling its pump.
type subtitleProbe struct {
	ctx       context.Context
	h         *MkvHandle
	hash      string
	fileID    int
	sample    []byte
	sampleOff int64
	trusted   bool
}

func (r subtitleProbe) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 || off >= r.h.size || int64(len(p)) > r.h.size-off {
		return 0, io.EOF
	}
	if start := off - r.sampleOff; start >= 0 && start <= int64(len(r.sample))-int64(len(p)) {
		return copy(p, r.sample[start:]), nil
	}
	if !r.trusted {
		if n := raCache.CopyTo(r.h.path, off, off+int64(len(p))-1, p); n == len(p) {
			return n, nil
		}
	}
	if r.h.usesWarmup && r.hash != "" && warmup.DiskWarmup != nil {
		if n, err := warmup.DiskWarmup.ReadAt(r.hash, r.fileID, p, off); err == nil && n == len(p) {
			return n, nil
		}
		if n, err := warmup.DiskWarmup.ReadTail(r.hash, r.fileID, p, off, r.h.size); err == nil && n == len(p) {
			return n, nil
		}
	}
	if r.hash == "" || nativeBridge == nil {
		return 0, errors.New("subtitle probe has no resolved source")
	}
	if errno := r.h.budgetGate(r.ctx, off, len(p)); errno != 0 {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		return 0, errSubtitleBudgetRefused
	}
	// Bound each slot wait and fetch so a progressing extended scan can complete
	// without keeping a stalled request alive for the lifetime of the mount.
	ctx, cancel := context.WithTimeoutCause(r.ctx, native.FetchBlockTimeout(), errSubtitleRangeTimeout)
	defer cancel()
	// Match the normal foreground read. An attached handle shares its pump's
	// slot, and only a handle without one acquires a temporary slot per fetch.
	if !r.h.hasSlot.Load() {
		select {
		case masterDataSemaphore <- struct{}{}:
			defer func() { <-masterDataSemaphore }()
		case <-ctx.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		if context.Cause(ctx) == errSubtitleRangeTimeout {
			return 0, errSubtitleRangeTimeout
		}
		return 0, err
	}
	if _, err := rewake(ctx, r.hash, r.h.magnet, r.fileID, torrentLive, r.h.wake); err != nil {
		if errors.Is(err, native.ErrNotStored) || errors.Is(err, native.ErrEngineNotReady) || !torrentLive(r.hash) {
			return 0, fmt.Errorf("wake subtitle source: %w", err)
		}
	}
	var n int
	var err error
	if r.h.cold != nil && (isScanRead(r.h) || r.h.shadowsActivePlayer()) {
		n, err = nativeBridge.FetchDemand(ctx, r.hash, r.fileID, r.h.size, off, p)
	} else {
		n, err = nativeBridge.FetchBlockContext(ctx, r.hash, r.fileID, off, p)
	}
	if s := enforcedSession(r.h.path); s != nil && n > 0 {
		s.countUnconfirmed(srcFetchBlock, n, off)
	}
	if err != nil {
		if context.Cause(ctx) == errSubtitleRangeTimeout {
			err = errSubtitleRangeTimeout
		}
		return n, fmt.Errorf("fetch subtitle metadata at %d: %w", off, err)
	}
	if n != len(p) {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}
