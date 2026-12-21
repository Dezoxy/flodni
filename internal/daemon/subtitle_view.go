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
	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/redact"
)

// subtitleView keeps an open handle's result even if that file's plan is evicted from
// the mount cache. An unresolved handle prepares the view afresh on each read.
type subtitleView struct {
	mount            *subtitleMount
	handleCtx        context.Context
	cancel           context.CancelFunc
	local            subtitlePlanCache
	settled          atomic.Pointer[subtitleOutcome]
	firstReadStarted atomic.Bool
}

var (
	errSubtitleRangeTimeout  = errors.New("subtitle metadata range timed out")
	errSubtitleBudgetRefused = errors.New("reader budget refused subtitle metadata")
)

func newSubtitleView(mount *subtitleMount) *subtitleView {
	ctx, cancel := context.WithCancel(context.Background())
	return &subtitleView{mount: mount, handleCtx: ctx, cancel: cancel}
}

func (h *MkvHandle) cancelSubtitleView() {
	if v := h.subtitleView; v != nil && v.cancel != nil {
		v.cancel()
	}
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

func (h *MkvHandle) presentSubtitleView(ctx context.Context, data []byte, off int64) (errno syscall.Errno, timedOut bool) {
	v := h.subtitleView
	projection, err := v.plan(ctx, h, data, off)
	if v.contextErr(ctx) != nil {
		return syscall.EINTR, false
	}
	if errors.Is(err, mkvfilter.ErrUnsupportedMP4) {
		return 0, false // a recognized unsupported container keeps its original view
	}
	if err != nil {
		return syscall.EIO, subtitleMetadataTimedOut(ctx, err) // the bytes' view is unknown: never expose the original on failure
	}
	if projection != nil {
		projection.Apply(data, off)
	}
	return 0, false
}

func (v *subtitleView) contextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.handleCtx != nil && v.handleCtx.Err() != nil || v.mount != nil && v.mount.ctx.Err() != nil {
		return context.Canceled
	}
	return nil
}

func (v *subtitleView) plan(ctx context.Context, h *MkvHandle, data []byte, off int64) (*mkvfilter.Projection, error) {
	if settled := v.settled.Load(); settled != nil {
		return settled.projection, settled.err
	}
	key := h.subtitleTarget()
	if key.hash == "" {
		if err := v.contextErr(ctx); err != nil {
			return nil, err
		}
		result := v.build(ctx, h, key, data, off, nil).outcome
		return result.projection, result.err
	}
	plans := &v.local
	if v.mount != nil {
		plans = &v.mount.plans
	}
	var handleDone <-chan struct{}
	if v.handleCtx != nil {
		handleDone = v.handleCtx.Done()
	}
	result := plans.plan(ctx, handleDone, key, func(preparation *subtitlePreparation) subtitleBuild {
		return v.build(ctx, h, key, nil, 0, preparation)
	})
	if result.err == nil || errors.Is(result.err, mkvfilter.ErrFormat) ||
		errors.Is(result.err, mkvfilter.ErrUnsupportedMP4) {
		if !v.settled.CompareAndSwap(nil, result) {
			result = v.settled.Load()
		}
	}
	return result.projection, result.err
}

func (v *subtitleView) build(ctx context.Context, h *MkvHandle, key subtitleFileKey, data []byte, off int64, preparation *subtitlePreparation) subtitleBuild {
	base, cancel := context.WithCancel(ctx)
	defer cancel()
	var disk *subtitlePlanDisk
	if v.mount != nil {
		stop := context.AfterFunc(v.mount.ctx, cancel)
		defer stop()
		disk = v.mount.disk
	}
	if v.handleCtx != nil {
		stop := context.AfterFunc(v.handleCtx, cancel)
		defer stop()
	}
	probe := subtitleProbe{ctx: base, h: h, hash: key.hash, fileID: key.fileID, sample: data, sampleOff: off}

	var projection *mkvfilter.Projection
	var err error
	var extended bool
	var started time.Time
	if key.hash == "" {
		if base.Err() == nil {
			started = time.Now()
		}
		projection, err = scanSubtitlePlan(probe, key.size, &extended)
	} else {
		resuming := preparation != nil
		if preparation == nil && base.Err() == nil {
			if cached, ok := disk.load(base, key); ok && base.Err() == nil {
				return subtitleBuild{outcome: &subtitleOutcome{projection: cached}}
			}
			preparation = newSubtitlePreparation(key.size)
		}
		if preparation == nil {
			err = base.Err()
		} else {
			if base.Err() == nil {
				noteSubtitlePassPressure() // first or resumed foreground metadata preparation
				started = time.Now()
				if resuming {
					subtitleMetrics.retries.Add(1)
				}
			}
			projection, err = preparation.resume(base, probe)
			extended = preparation.extended
			if preparation.next == nil {
				preparation = nil
			}
		}
		if err == nil {
			err = base.Err()
			if err == nil {
				disk.save(key, projection)
			}
		}
	}
	if !started.IsZero() {
		subtitleMetrics.observePreparation(started, base, err)
	}
	if !extended && err != nil && base.Err() == nil &&
		!errors.Is(err, errSubtitleBudgetRefused) && !errors.Is(err, mkvfilter.ErrUnsupportedMP4) {
		logger.Warn("Could not prepare embedded subtitle view", "file", filepath.Base(h.path), "err", redact.Err(err))
	}
	ownerErr := ctx.Err()
	if ownerErr == nil && v.handleCtx != nil {
		ownerErr = v.handleCtx.Err()
	}
	// Cancellation of the FUSE request or open handle allows a live alias to take over.
	// A range timeout is shared by the current waiters.
	ownerCanceled := ownerErr != nil && base.Err() != nil && errors.Is(err, base.Err())
	return subtitleBuild{outcome: &subtitleOutcome{projection, err}, ownerCanceled: ownerCanceled, paused: preparation}
}

func scanSubtitlePlan(reader io.ReaderAt, size int64, extended *bool) (*mkvfilter.Projection, error) {
	start := time.Now()
	log := logger
	projection, err := mkvfilter.PlanWithOptions(reader, size, mkvfilter.PlanOptions{OnExtendedScan: func() {
		*extended = true
		log.Info("[Subtitles] Extended Matroska scan started")
	}})
	if *extended {
		if err != nil {
			log.Info("[Subtitles] Extended Matroska scan ended", "elapsed_ms", time.Since(start).Milliseconds(), "err", redact.Err(err))
		} else {
			log.Info("[Subtitles] Extended Matroska scan complete", "elapsed_ms", time.Since(start).Milliseconds())
		}
	}
	return projection, err
}

// subtitleProbe prepares resolved files from exact, verified engine ranges.
// An unresolved handle can only use its raw sample and matching RAM bytes.
type subtitleProbe struct {
	ctx       context.Context
	h         *MkvHandle
	hash      string
	fileID    int
	sample    []byte
	sampleOff int64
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
	if r.hash == "" {
		if start := off - r.sampleOff; start >= 0 && start <= int64(len(r.sample))-int64(len(p)) {
			return copy(p, r.sample[start:]), nil
		}
		if n := raCache.CopySourceTo(r.h.path, off, off+int64(len(p))-1, p, r.h.ram); n == len(p) {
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
		if errors.Is(err, native.ErrNotStored) || errors.Is(err, native.ErrEngineNotReady) || noteStoredWakeIssue(err) || !torrentLive(r.hash) {
			return 0, fmt.Errorf("wake subtitle source: %w", err)
		}
	}
	n, err := nativeBridge.FetchDemand(torr.WithVerifiedDemand(ctx), r.hash, r.fileID, r.h.size, off, p)
	if n > 0 {
		subtitleMetrics.verifiedBytes.Add(int64(n))
		if s := enforcedSession(r.h.path); s != nil {
			s.countUnconfirmed(srcFetchBlock, n, off)
		}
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
