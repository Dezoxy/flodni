package daemon

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/web"
	"flodni/internal/library"
	"flodni/internal/vfs"
	"flodni/internal/warmup"

	"github.com/anacrolix/torrent/metainfo"
)

type coldStub struct {
	path, url, hash string
	size            int64
	index           int
}

func (s coldStub) stillCurrent() bool {
	data, info, err := vfs.ReadStubBytes(s.path)
	if err != nil {
		return false
	}
	m, err := vfs.ParseMetadata(data, info, s.path, vfs.VideoSizeLimits)
	return err == nil && m.URL == s.url && m.Size == s.size
}

var residentColdFileLength = func(hash string, index int) (int64, bool) {
	return web.BTS.GetTorrent(metainfo.NewHashFromHex(hash)).CachedResidentFileLength(index)
}

// A matching cached ID and size give the same answer as the full resolver
// without copying the file list for every episode a scanner actually reads.
func (s coldStub) residentTarget() (library.OpenTarget, bool) {
	if n, ok := residentColdFileLength(s.hash, s.index); ok && n == s.size {
		return library.OpenTarget{Hash: s.hash, FileIndex: s.index}, true
	}
	return library.OpenTarget{}, false
}

func (s coldStub) target(files []library.TorrentFile) (library.OpenTarget, error) {
	if len(files) == 0 {
		return library.OpenTarget{}, library.ErrOpenTargetUnresolved
	}
	t, err := library.ResolveOpenTarget(s.hash, s.index, s.size, s.path, files)
	if errors.Is(err, library.ErrStubMismatch) {
		noteStubIndexMismatch(s.path, s.hash, s.index, 0, true)
	} else if err == nil && s.index != t.FileIndex {
		noteStubIndexMismatch(s.path, s.hash, s.index, t.FileIndex, false)
	}
	return t, err
}

type coldScan struct {
	stub     *coldStub
	ctx      context.Context
	cancel   context.CancelFunc
	resolve  chan struct{} // one resolver, with cancellable waiters
	resolved atomic.Bool
	proved   atomic.Bool // this handle delivered enough consecutive reads to infer playback
	pid, uid uint32

	registered bool // under coldOpens.mu
	readEnd    int64
	advances   int // readEnd and advances are protected by MkvHandle.mu
}

// Counting live cold opens by stub identity avoids a scan through every other open
// handle for each episode of a large pack. A replacement has a different identity and
// invalidates the kernel page cache on its first open.
var coldOpens = struct {
	mu sync.Mutex
	n  map[coldStub]int
}{n: make(map[coldStub]int)}

func (s *coldScan) register() bool {
	coldOpens.mu.Lock()
	defer coldOpens.mu.Unlock()
	other := coldOpens.n[*s.stub] > 0
	coldOpens.n[*s.stub]++
	s.registered = true
	return other
}

func (s *coldScan) unregister() {
	coldOpens.mu.Lock()
	defer coldOpens.mu.Unlock()
	if !s.registered {
		return
	}
	count := coldOpens.n[*s.stub]
	if count == 1 {
		delete(coldOpens.n, *s.stub)
	} else {
		coldOpens.n[*s.stub]--
	}
	s.registered = false
}

func newColdScan(stub *coldStub) *coldScan {
	ctx, cancel := context.WithCancel(context.Background())
	return &coldScan{stub: stub, ctx: ctx, cancel: cancel, resolve: make(chan struct{}, 1), readEnd: -1}
}

func (h *MkvHandle) prepareColdRead(ctx context.Context, off int64, size int) syscall.Errno {
	s := h.cold
	if s.resolved.Load() {
		return 0
	}
	select {
	case s.resolve <- struct{}{}:
		defer func() { <-s.resolve }()
	case <-ctx.Done():
		return syscall.EINTR
	}
	if err := ctx.Err(); err != nil {
		return syscall.EINTR
	}
	if h.wakeRefused.Load() {
		return errnoWakeRefused
	}
	if s.resolved.Load() {
		return 0
	}
	if !s.stub.stillCurrent() {
		return syscall.EIO
	}
	target, verified := s.stub.residentTarget()
	if !verified {
		files := knownFiles(s.stub.hash)
		if len(files) == 0 {
			// Older stored records may lack the saved file list. Resolve against the
			// loaded metadata in that case, without falling back to the stub index.
			if errno := h.budgetGate(ctx, off, size); errno != 0 {
				return errno
			}
			if errno := h.wakeColdTarget(ctx, s.stub.hash, s.stub.index); errno != 0 {
				return errno
			}
			files = engineFileList(s.stub.hash)
		}
		var err error
		target, err = s.stub.target(files)
		if err != nil {
			return syscall.EIO
		}
	}
	if ctx.Err() != nil {
		return syscall.EINTR
	}
	if !s.stub.stillCurrent() {
		return syscall.EIO
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released.Load() || s.ctx.Err() != nil {
		return syscall.EINTR
	}
	h.hash, h.fileID = target.Hash, target.FileIndex
	h.holdFile(h.hash, h.fileID)
	headReady, tailReady := false, false
	if warmup.DiskWarmup != nil {
		headReady = warmup.DiskWarmup.HeadReady(h.hash, h.fileID)
		tailReady = warmup.DiskWarmup.TailReady(h.hash, h.fileID)
	}
	ttffRegister(h.path, h.size, h.hash, h.fileID, headReady, tailReady)
	noteReaderCaller(h.path, s.pid, s.uid)
	// RAM chunks are keyed by mount path, rather than by torrent and file ID.
	// Reuse them only when their registered target agrees. Serialize this check
	// with concurrent first reads of the same cold stub.
	t := tailFillTarget{hash: h.hash, fileID: h.fileID, size: h.size}
	coldOpens.mu.Lock()
	if old, ok := tailFillTargets.Load(h.path); !ok || old.(tailFillTarget) != t {
		raCache.Drop(h.path, 0, math.MaxInt64)
		tailFillTargets.Store(h.path, t)
	}
	coldOpens.mu.Unlock()
	markColdOpen(h.path, warmup.FileKey{Hash: h.hash, FileIdx: h.fileID}, headReady)
	raCache.SwitchContext(h.path)
	s.resolved.Store(true)
	return 0
}

func (h *MkvHandle) wakeColdRead(ctx context.Context, hash string, index int) syscall.Errno {
	if ctx.Err() != nil {
		return syscall.EINTR
	}
	if torrentLive(hash) {
		return 0
	}
	select {
	case h.cold.resolve <- struct{}{}:
		defer func() { <-h.cold.resolve }()
	case <-ctx.Done():
		return syscall.EINTR
	}
	return h.wakeColdTarget(ctx, hash, index)
}

// wakeColdTarget is used under the resolver gate so simultaneous misses on one
// handle cannot consume multiple wake slots before the torrent becomes resident.
func (h *MkvHandle) wakeColdTarget(ctx context.Context, hash string, index int) syscall.Errno {
	if ctx.Err() != nil {
		return syscall.EINTR
	}
	if h.wakeRefused.Load() {
		return errnoWakeRefused
	}
	if h.wake == nil || nativeBridge == nil {
		return syscall.EIO
	}
	woke, err := rewake(ctx, hash, h.magnet, index, torrentLive, h.wake)
	switch {
	case ctx.Err() != nil:
		return syscall.EINTR
	case errors.Is(err, native.ErrNotStored):
		if h.wakeRefused.CompareAndSwap(false, true) {
			noteWakeRefused(h.path, hash, "read")
		}
		return errnoWakeRefused
	case errors.Is(err, native.ErrEngineNotReady):
		noteEngineNotReady(h.path, "read")
		return errnoWakeRefused
	case err != nil:
		logActivationFailed("read activation", h.path, err)
		return syscall.EIO
	case woke:
		countReopen(h.path, hash)
	}
	return 0
}

// noteColdReadProgress infers playback from completed contiguous reads of streaming
// size. It does not record a resume offset or mark the file played.
func (h *MkvHandle) noteColdReadProgress(off int64, n int) {
	s := h.cold
	if s == nil || off >= max(warmup.TailStart(h.size), h.size/2) {
		return
	}
	value, ok := app.playbackRegistry.Load(h.path)
	if !ok {
		return
	}
	ps := value.(*PlaybackState)
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.readEnd == off && int64(n) >= gc().StreamingThreshold/4 {
		s.advances++
	} else {
		s.advances = 0
	}
	s.readEnd = off + int64(n)
	if s.advances >= primaryProofReads && s.readEnd > 2*1024*1024 {
		ps.mu.Lock()
		if !ps.IsStopped && !ps.IsHealthy {
			h.streamedOnce.Store(true)
			s.proved.Store(true)
			ps.coldInferredAt = time.Now()
		}
		ps.mu.Unlock()
	}
}

// readColdDemand runs only after a cache miss and the reader-budget gate. It never
// attaches a pump, creates a read-ahead flight, or queues an SSD verification fill,
// even when PumpOnOpen is enabled.
func (h *MkvHandle) readColdDemand(ctx context.Context, source subtitleFileKey, dest []byte, off int64, streaming bool) (int, syscall.Errno) {
	select {
	case masterDataSemaphore <- struct{}{}:
		defer func() { <-masterDataSemaphore }()
	case <-ctx.Done():
		return 0, syscall.EINTR
	case <-time.After(30 * time.Second):
		return 0, syscall.ETIMEDOUT
	}
	if !streaming {
		rateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := globalRateLimiter.Acquire(rateCtx); err != nil {
			if ctx.Err() != nil {
				return 0, syscall.EINTR
			}
			return 0, vfs.ToErrno(err)
		}
	}

	start := time.Now()
	for attempt := 0; attempt < 3; attempt++ {
		if errno := h.wakeColdRead(ctx, source.hash, source.fileID); errno != 0 {
			return 0, errno
		}
		n, err := nativeBridge.FetchDemand(ctx, source.hash, source.fileID, source.size, off, dest)
		if ctx.Err() != nil {
			h.noteLiveReadTimeout(ctx, n, err)
			return 0, syscall.EINTR
		}
		if err == nil && n > 0 {
			h.mu.Lock()
			h.lastLen, h.lastTime = n, start
			h.mu.Unlock()
			ttffRead(h.path, srcFetchBlock, time.Since(start), n, off, stallRoleOf(h, false))
			noteFetchStall(h.path, false)
			globalCleanupManager.UpdateOffset(h.path, off, n)
			return n, 0
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return 0, syscall.EINTR
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	ttffReadFailed(h.path)
	return 0, syscall.EIO
}
