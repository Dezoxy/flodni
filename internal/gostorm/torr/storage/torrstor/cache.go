package torrstor

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"

	"flodni/internal/gostorm/log"
	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/storage/state"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	torrenttypes "github.com/anacrolix/torrent/types"
)

// runRecovered runs fn, turning a panic into a log line instead of unwinding the caller.
// Loops must wrap each iteration with it: safeGo's recovery is outside the loop, so a panic
// there ends the goroutine for good.
func runRecovered(what string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.TLogln("[PANIC]", what, "recovered:", r)
		}
	}()
	fn()
}

// safeGo runs a function in a new goroutine with panic recovery.
func safeGo(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.TLogln("[PANIC] Background goroutine recovered:", r)
			}
		}()
		fn()
	}()
}

type Cache struct {
	storage.TorrentImpl
	storage *Storage

	capacity int64
	// openSize is the size the cache was opened with, before Init settled capacity.
	// Its read-ahead derives from it, so a later CacheSize change cannot push the
	// read-ahead of a loaded torrent past the cache it has.
	openSize int64
	filled   int64
	hash     metainfo.Hash

	pieceLength int64
	pieceCount  int
	// totalLength is the torrent's size: the last piece is shorter than pieceLength.
	totalLength int64

	pieces map[int]*Piece

	readers   map[*Reader]struct{}
	muReaders sync.RWMutex

	activeReaders atomic.Int32
	// nOpenEnded and nBounded count the registered readers by kind: a reader is open-ended until
	// SetBounded. Atomics, so the write path can read them without muReaders (metrics.go).
	nOpenEnded atomic.Int32
	nBounded   atomic.Int32
	// nActiveOpen counts the registered open-ended readers in use: the divisor of the protected
	// window (windowDivisor). Reader.syncActive keeps it.
	nActiveOpen atomic.Int32
	// grace holds the windows of open-ended readers that closed in the last reconnectGrace
	// (keep.go). Written under muReaders for writing, read under it for reading: no lock of its
	// own. clock replaces time.Now for tests.
	grace []graceRange
	// graceUntil is the latest end (UnixNano) of an entry in grace, 0 when none counts: the
	// cleaner's tick clears priorities once it has passed (clearIfGraceOver).
	graceUntil atomic.Int64
	clock      func() time.Time

	isRemove     atomic.Bool
	isClosed     atomic.Bool
	IsAggressive bool         // V217: Aggressive download priority
	MasterLimit  int          // V218: Master limit from config.json
	lastCleanNS  atomic.Int64 // throttle stamp, read before muRemove is held
	lastEvictLog time.Time    // rate-limits the starved-eviction warning
	muRemove     sync.Mutex
	torrent      *torrent.Torrent
	cleanTrigger chan struct{} // V227: Rate-limited cleanup trigger (never closed — use cleanStop)
	cleanStop    chan struct{} // V280: Closed on Cache.Close() to stop the goroutine

	// lastStrandedNS is the last dropStrandedPartials scan.
	lastStrandedNS atomic.Int64
	// forgetPartial makes the torrent forget a piece's chunks; nil means c.torrent's
	// ForgetPartialPiece. A seam for tests: the engine's dirty bits are not reachable from here.
	forgetPartial func(id int) bool

	// V279: Track which pieces have non-None priority set by us.
	// clearPriority() iterates this (~25 entries) instead of all c.pieces (~512).
	// Eliminates O(N_cached) PieceState(rLock) calls per cleanup cycle.
	localPriority map[int]torrenttypes.PiecePriority
	muPriority    sync.Mutex // protects localPriority

	// V305: Bitmap for O(1) piece-in-range check during eviction.
	// Replaces O(N*R) inRanges() scan with O(N) array lookup.
	pieceInRange []bool

	// Backing capacity attached to pieces, excluding spare buffers. The
	// shared budget samples this without traversing or locking any pieces.
	inUseBytes atomic.Int64

	// free holds spare piece buffers for reuse inside this cache only. A cache's piece length
	// never changes, so a buffer taken from here always fits - and unlike sync.Pool the
	// collector does not drain it, which is what made the shared pool useless: at 37.9 GC/min
	// a recycled buffer lived ~3s, and make() still ran 34,883 times for 96GB, 42% of every
	// byte the process allocated. Bounded by freeCap: one eviction is followed by one
	// allocation, so a few spare buffers absorb the handoff without holding the cache twice.
	free      [][]byte
	freeCap   int
	freeBytes atomic.Int64
	muFree    sync.Mutex
	// wakePending is set while a coalesced wake is scheduled (scheduleWake).
	wakeMu      sync.Mutex
	wakePending bool

	// bg counts the goroutines this cache starts (the cleaner loop and the cleanups that follow
	// a reader closing). Close joins them after it unlocks muReaders, which they take.
	// bgMu orders every Add before that Wait: once Close has set bgClosed, goBG starts nothing.
	bg       sync.WaitGroup
	bgMu     sync.Mutex
	bgClosed bool
}

// goBG is safeGo for a goroutine bg tracks. It starts nothing on a closed cache.
func (c *Cache) goBG(fn func()) {
	c.bgMu.Lock()
	if c.bgClosed {
		c.bgMu.Unlock()
		return
	}
	c.bg.Add(1)
	c.bgMu.Unlock()
	safeGo(func() {
		defer c.bg.Done()
		fn()
	})
}

// getBuffer returns a spare buffer of exactly pieceLength, or nil when none is held.
func (c *Cache) getBuffer() []byte {
	c.muFree.Lock()
	defer c.muFree.Unlock()
	if len(c.free) == 0 {
		return nil
	}
	b := c.free[len(c.free)-1]
	c.free[len(c.free)-1] = nil
	c.free = c.free[:len(c.free)-1]
	c.freeBytes.Add(-int64(cap(b)))
	return b
}

// putBuffer keeps a buffer for reuse, up to freeCap. A buffer of the wrong length, or one
// offered to a closed or uninitialised cache, is dropped for the collector.
func (c *Cache) putBuffer(b []byte) {
	if int64(len(b)) != c.pieceLength || c.pieceLength == 0 || c.isClosed.Load() {
		return
	}
	c.muFree.Lock()
	defer c.muFree.Unlock()
	if c.isClosed.Load() || len(c.free) >= c.freeCap {
		return
	}
	c.free = append(c.free, b)
	c.freeBytes.Add(int64(cap(b)))
}

func NewCache(capacity int64, storage *Storage) *Cache {
	ret := &Cache{
		capacity:      capacity,
		openSize:      capacity,
		filled:        0,
		pieces:        make(map[int]*Piece),
		storage:       storage,
		readers:       make(map[*Reader]struct{}),
		cleanTrigger:  make(chan struct{}, 1), // V227: Non-blocking trigger, never closed
		cleanStop:     make(chan struct{}),    // V280: Closed on Cache.Close()
		localPriority: make(map[int]torrenttypes.PiecePriority),
	}
	// V227: Background cleaning goroutine
	ret.goBG(func() {
		// A seek followed by silence wakes nothing, so the stranded-partial sweep has its own tick.
		tick := time.NewTicker(strandedTickEvery)
		defer tick.Stop()
		for {
			select {
			case <-ret.cleanStop:
				return
			case <-ret.cleanTrigger:
				runRecovered("cleanPieces", ret.cleanPieces)
			case <-tick.C:
				runRecovered("sweepStranded", ret.sweepIfStranded)
				runRecovered("clearIfGraceOver", ret.clearIfGraceOver)
			}
		}
	})
	return ret
}

func (c *Cache) Init(info *metainfo.Info, hash metainfo.Hash) {
	log.TLogln("Create cache for:", info.Name, hash.HexString())
	if c.capacity == 0 {
		c.capacity = info.PieceLength * 4
	}

	c.pieceLength = info.PieceLength
	c.pieceCount = info.NumPieces()
	c.totalLength = info.TotalLength()
	c.hash = hash
	// A byte budget, not a piece count: the cleaner evicts at most once per second, so a
	// batch is throughput/second worth of pieces - about 8 at 63MB/s with 8MB pieces. Sizing
	// on a fraction of the piece count did the opposite of what was needed, shrinking the
	// freelist exactly where pieces are largest: 4K streaming got freeCap 2 against batches
	// of 8, and 90% of the freed buffers were dropped for the collector to re-allocate.
	c.freeCap = int(c.capacity / 4 / c.pieceLength)
	if c.freeCap < 2 {
		c.freeCap = 2
	}

	c.pieceInRange = make([]bool, c.pieceCount)
	for i := 0; i < c.pieceCount; i++ {
		c.pieces[i] = NewPiece(i, c)
	}
	openCaches.Store(c, struct{}{})
}

// LastDelivery returns the latest completion time (Unix seconds) among pieces
// first..last inclusive, and how many of them carry a stamp (Dezoxy fork). It reads
// 0, 0 for a nil or closed cache.
func (c *Cache) LastDelivery(first, last int) (unix int64, pieces int) {
	if c == nil {
		return 0, 0
	}
	c.muReaders.RLock()
	defer c.muReaders.RUnlock()
	for i := first; i <= last; i++ {
		p := c.pieces[i]
		if p == nil {
			continue
		}
		if at := p.completedAt.Load(); at > 0 {
			pieces++
			unix = max(unix, at)
		}
	}
	return unix, pieces
}

// RefetchedSince reports whether a piece first..last inclusive completed again, after an
// eviction, at or after since (Unix seconds). A stalled read asks it with the second it began
// in: a piece the read waited on that had completed before and came a second time is a piece
// the cache evicted. A first completion is not a refetch, and checking the pieces after the
// read could not tell the two apart (every piece it waited on is complete by then). It reads
// the pieces' atomics under the reader read lock, like LastDelivery, and reports false for a
// nil or closed cache.
func (c *Cache) RefetchedSince(first, last int, since int64) bool {
	if c == nil {
		return false
	}
	c.muReaders.RLock()
	defer c.muReaders.RUnlock()
	for i := first; i <= last; i++ {
		if p := c.pieces[i]; p != nil {
			if at := p.refetchedAt.Load(); at > 0 && at >= since {
				return true
			}
		}
	}
	return false
}

func (c *Cache) SetTorrent(torr *torrent.Torrent) {
	if c == nil {
		return
	}
	c.muReaders.Lock()
	c.torrent = torr
	c.muReaders.Unlock()
}

func (c *Cache) SetAggressive(enabled bool, masterLimit int) {
	c.muReaders.Lock()
	defer c.muReaders.Unlock()
	c.IsAggressive = enabled
	if masterLimit > 0 {
		c.MasterLimit = masterLimit
	}
}

func (c *Cache) Piece(m metainfo.Piece) storage.PieceImpl {
	c.muReaders.RLock()
	defer c.muReaders.RUnlock()
	if val, ok := c.pieces[m.Index()]; ok {
		return val
	}
	return &PieceFake{}
}

// Close releases the cache and returns once its background goroutines (cleaner, post-reader
// cleanups) have finished. A repeated Close joins them too.
//
// Those goroutines take the engine's client lock, so Close must not run under anything the
// client lock's holders can wait for: not Storage.mu (OpenTorrent takes it under the client
// lock; Storage.CloseHash and Close release it before calling this), not the engine's storage
// lock. The engine's own storage-close hook, which runs under the
// torrent's storage write lock (a piece hash start holds the client lock while it waits for
// that lock), is closeNoWait for that reason.
func (c *Cache) Close() error {
	_ = c.closeNoWait()
	c.bg.Wait()
	return nil
}

// closeNoWait is Close without the join.
func (c *Cache) closeNoWait() error {
	c.bgMu.Lock()
	c.bgClosed = true
	c.bgMu.Unlock()
	c.muReaders.Lock()
	if c.isClosed.Load() {
		c.muReaders.Unlock()
		return nil
	}
	c.isClosed.Store(true)

	if c.torrent != nil {
		log.TLogln("Close cache for:", c.torrent.Name(), c.hash)
	} else {
		log.TLogln("Close cache for:", c.hash)
	}

	close(c.cleanStop)
	openCaches.Delete(c)

	// Note: c.storage.caches cleanup is handled by Storage.CloseHash() and Storage.Close()
	// to avoid concurrent map modification during range iteration in Storage.Close().

	// Free the piece buffers before dropping the map. Nilling c.pieces does not make them
	// collectable: the anacrolix fork caches storage.Piece on every torrent piece
	// (piece.cachedStorage), so each *Piece stays reachable from there and pins its whole buffer
	// - 773MB still held after 35h with nothing playing. drop, not Release: recycling into the
	// global pool makes a torrent with a different piece length miss on every allocation. And
	// mPiece, not Piece.Release: the latter takes c.muReaders.RLock, held for writing here, and
	// a Go RWMutex is not reentrant.
	for _, p := range c.pieces {
		p.mPiece.drop()
	}

	c.muFree.Lock()
	c.free = nil
	c.freeBytes.Store(0)
	c.muFree.Unlock()

	c.readers = nil
	c.pieces = nil
	c.grace = nil
	c.graceUntil.Store(0)
	c.muReaders.Unlock()

	if settings.BTsets.RemoveCacheOnDrop {
		name := filepath.Join(settings.BTsets.TorrentsSavePath, c.hash.HexString())
		if name != "" && name != "/" {
			if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
				log.TLogln("Error remove cache dir:", name, err)
			}
		}
	}

	return nil
}

// removePiece returns the active bytes it released. The final piece may
// occupy only part of its buffer. A candidate may have been released or
// begun a partial refetch since the scan, so check under the write lock.
func (c *Cache) removePiece(piece *Piece) int64 {
	mem := piece.mPiece
	mem.mu.Lock()
	size := atomic.LoadInt64(&piece.Size)
	if c.isClosed.Load() || !piece.Complete.Load() || size <= 0 || mem.buffer == nil {
		mem.mu.Unlock()
		return 0
	}
	mem.releaseLocked()
	mem.mu.Unlock()
	piece.notifyReleased()
	return size
}

func (c *Cache) AdjustRA(readahead int64) {
	if settings.BTsets.CacheSize == 0 {
		c.capacity = readahead * 3
	}
	if c.Readers() > 0 {
		// Split by the same divisor getOffsetRange uses, or the readahead outruns the window.
		perReader := perReaderReadahead(readahead, c.windowDivisor())
		c.muReaders.RLock()
		for r := range c.readers {
			if r.bounded.Load() {
				r.SetReadahead(r.clampBounded(perReader))
				continue
			}
			r.SetReadahead(perReader)
		}
		c.muReaders.RUnlock()
	}
}

func (c *Cache) GetState() *state.CacheState {
	cState := new(state.CacheState)

	piecesState := make(map[int]state.ItemState, 0)
	var fill int64 = 0

	c.muReaders.RLock()
	if len(c.pieces) > 0 {
		for _, p := range c.pieces {
			if sz := atomic.LoadInt64(&p.Size); sz > 0 {
				fill += sz
				priority := 0
				if c.torrent != nil {
					priority = int(c.torrent.PieceState(p.Id).Priority)
				}
				piecesState[p.Id] = state.ItemState{
					Id:        p.Id,
					Size:      atomic.LoadInt64(&p.Size),
					Length:    c.pieceLength,
					Completed: p.Complete.Load(),
					Priority:  priority,
				}
			}
		}
	}
	c.muReaders.RUnlock()

	readersState := make([]*state.ReaderState, 0)

	if c.Readers() > 0 {
		c.muReaders.RLock()
		for r := range c.readers {
			rng := r.getPiecesRange()
			pc := r.getReaderPiece()
			readersState = append(readersState, &state.ReaderState{
				Start:  rng.Start,
				End:    rng.End,
				Reader: pc,
			})
		}
		c.muReaders.RUnlock()
	}

	atomic.StoreInt64(&c.filled, fill)
	cState.Capacity = c.capacity
	cState.PiecesLength = c.pieceLength
	cState.PiecesCount = c.pieceCount
	cState.Hash = c.hash.HexString()
	cState.Filled = fill
	cState.Pieces = piecesState
	cState.Readers = readersState
	return cState
}

// V255: Lightweight priority update without cleanup/eviction.
// Only iterates reader ranges + ~25 active pieces. Safe to call on every trigger.
// Prevents micro-stutters at cache boundary by keeping piece priorities aligned
// with the reader position without waiting for the 1-second cleanup throttle.
func (c *Cache) refreshPriorities() {
	if c.isClosed.Load() {
		return
	}
	ranges := make([]Range, 0)
	c.muReaders.RLock()
	if c.torrent == nil || c.pieces == nil || c.readers == nil {
		c.muReaders.RUnlock()
		return
	}
	for r := range c.readers {
		if r.isUse {
			ranges = append(ranges, r.getPiecesRange())
		}
	}
	c.muReaders.RUnlock()
	ranges = mergeRange(ranges)
	c.setLoadPriority(ranges)
}

func (c *Cache) cleanPieces() {
	if c.isRemove.Load() || c.isClosed.Load() {
		return
	}

	// V255: Always update priorities immediately (cheap, ~25 pieces).
	// This prevents micro-stutters at cache/download boundary where the reader
	// would block up to 1s on waitAvailable() before priorities were updated.
	c.refreshPriorities()

	now := time.Now()
	c.evictIfDue(now)
	// After eviction: each candidate waits on the engine's client lock, and eviction must not.
	c.dropStrandedPartials(now)
}

// evictIfDue is the eviction half of cleanPieces.
func (c *Cache) evictIfDue(now time.Time) {
	// V138: Throttle the cleaner's eviction to at most once per second, unless we are near
	// capacity (>90%). MarkComplete evicts through evictNow and skips this throttle.
	if now.UnixNano()-c.lastCleanNS.Load() < int64(time.Second) && atomic.LoadInt64(&c.filled) < (c.capacity*9)/10 {
		return
	}

	// V94: Use TryLock to avoid goroutine pile-up during high-speed streaming
	if !c.muRemove.TryLock() {
		return
	}
	c.evictOverCapacity(now)
}

// evictNow evicts down to capacity without the once-a-second throttle, waiting for a running
// eviction instead of skipping. The piece that is completing is counted already, so a cache that
// is full does not report every piece complete for the second until the next scheduled eviction.
func (c *Cache) evictNow() {
	if c.isClosed.Load() || c.capacity <= 0 {
		return
	}
	if c.activeBytes() <= c.capacity {
		return
	}
	c.muRemove.Lock()
	c.evictOverCapacity(time.Now())
}

func (c *Cache) activeBytes() int64 {
	c.muReaders.RLock()
	pieces := c.pieces
	c.muReaders.RUnlock()
	var stored int64
	for _, p := range pieces {
		stored += atomic.LoadInt64(&p.Size)
	}
	return stored
}

// evictOverCapacity drops the oldest evictable pieces while the cache holds more than its
// capacity. The caller holds muRemove; it is released here.
func (c *Cache) evictOverCapacity(now time.Time) {
	c.isRemove.Store(true)
	c.lastCleanNS.Store(now.UnixNano())
	defer func() {
		c.isRemove.Store(false)
		c.muRemove.Unlock()
	}()

	remPieces, view, filled := c.scanEvictable()
	if filled > c.capacity {
		// Only the starved case is worth reporting: nothing evictable while over
		// capacity means the protected window is too wide for the configured cache
		// and the reader will thrash. Logging every cycle floods the log at several
		// lines per second during playback.
		if len(remPieces) == 0 && time.Since(c.lastEvictLog) > time.Minute {
			c.lastEvictLog = time.Now()
			readers := int64(c.windowDivisor())
			// protected/reader is derived from the capacity (getOffsetRange's 0.85
			// safety factor split across open-ended readers), not measured off the reader.
			log.TLogln("[CacheEvict] nothing evictable — readers:", readers,
				"protected/reader(MB):", c.capacity/readers*85/100>>20,
				"filled(MB):", filled>>20, "capacity(MB):", c.capacity>>20)
		}
		c.evictCandidates(remPieces, view)
	}
}

// evictCandidates consumes the scan in order, while muRemove is held.
func (c *Cache) evictCandidates(candidates []*Piece, view evictView) {
	// Even a later candidate may have been released while the scan sorted
	// the list. Refresh once before dropping the first eligible piece.
	filled := c.activeBytes()
	for len(candidates) > 0 && filled > c.capacity && !c.isClosed.Load() {
		p := candidates[0]
		candidates = candidates[1:]
		// If exactly one whole piece will do, try it before a short tail.
		// Keep the tail as a fallback if the next candidate went away.
		if filled-c.capacity == c.pieceLength && p.Id == c.pieceCount-1 &&
			atomic.LoadInt64(&p.Size) < c.pieceLength && len(candidates) > 0 {
			p, candidates[0] = candidates[0], p
		}
		released := c.removePiece(p)
		if released == 0 {
			// A stale candidate changes the starting balance. Recheck it
			// without crediting this pass for another release.
			filled = c.activeBytes()
			continue
		}
		filled -= released
		countEviction(view, p.Id)
	}
	atomic.StoreInt64(&c.filled, filled)
}

func (c *Cache) getRemPieces() []*Piece {
	pieces, _, _ := c.scanEvictable()
	return pieces
}

// scanEvictable returns the candidates, reader view and active bytes from
// one scan. GetState can publish a different snapshot to c.filled at any time.
func (c *Cache) scanEvictable() ([]*Piece, evictView, int64) {
	piecesRemove := make([]*Piece, 0)
	view := newEvictView()
	fill := int64(0)

	ranges := make([]Range, 0)
	c.muReaders.RLock()
	if c.isClosed.Load() || c.pieces == nil || c.readers == nil {
		c.muReaders.RUnlock()
		return nil, view, 0
	}
	// Capture the map under the lock: the scan below runs unlocked, and Close nils the field
	// while holding the write lock. The captured map stays valid on its own - a concurrent
	// Close only means the sizes read from it are already zero.
	pieces := c.pieces
	for r := range c.readers {
		r.checkReader()
		if r.inUse() {
			ranges = append(ranges, r.getPiecesRange())
		}
		view.add(r.getReaderPiece(), !r.bounded.Load())
	}
	// A reader that closed a moment ago still protects its window, and still counts as an
	// open-ended reader for the eviction order; the metrics view keeps to the readers that exist.
	order := view
	for _, g := range c.liveGraceLocked(c.now()) {
		ranges = append(ranges, g.rng)
		order.add(g.pos, true)
	}
	c.muReaders.RUnlock()
	ranges = mergeRange(ranges)

	// V305: Rebuild bitmap for O(1) piece-in-range checks
	fillPieceInRange(c.pieceInRange, ranges, c.pieceCount)

	for id, p := range pieces {
		sz := atomic.LoadInt64(&p.Size)
		if sz > 0 {
			fill += sz
		}
		// Bounds-checked: NewCache starts the cleaner before Init sizes the bitmap.
		inRange := id < len(c.pieceInRange) && c.pieceInRange[id]
		if !pieceEvictable(sz, p.Complete.Load(), inRange) {
			continue
		}
		if !c.isIdInFileBE(ranges, id) {
			piecesRemove = append(piecesRemove, p)
		}
	}

	c.clearPriority()
	c.setLoadPriority(ranges)

	// By class first, then by age: what no open-ended reader is about to read goes before the
	// unread read-ahead of one, however old. Only an order: when capacity needs it, the last
	// class is evicted too.
	sort.Slice(piecesRemove, func(i, j int) bool {
		ci, cj := order.class(piecesRemove[i].Id), order.class(piecesRemove[j].Id)
		if ci != cj {
			return ci < cj
		}
		return atomic.LoadInt64(&piecesRemove[i].Accessed) < atomic.LoadInt64(&piecesRemove[j].Accessed)
	})

	atomic.StoreInt64(&c.filled, fill)
	return piecesRemove, view, fill
}

func (c *Cache) setLoadPriority(ranges []Range) {
	if c.torrent == nil {
		return
	}
	c.muReaders.RLock()
	changed := false
	// Dynamic priority window based on cache capacity (10% of cache in pieces, minimum 5)
	highPriorityWindow := int(c.capacity / c.pieceLength / 10)
	if highPriorityWindow < 5 {
		highPriorityWindow = 5
	}
	for r := range c.readers {
		if !r.isUse {
			continue
		}
		if c.isIdInFileBE(ranges, r.getReaderPiece()) {
			continue
		}
		readerPos := r.getReaderPiece()
		readerRAHPos := r.getReaderRAHPiece()
		end := r.getPiecesRange().End

		numReaders := len(c.readers)
		if numReaders == 0 {
			numReaders = 1
		}

		// V218: Use MasterLimit from config.json if available, otherwise fallback to GoStorm settings
		effectiveLimit := settings.BTsets.ConnectionsLimit
		if c.MasterLimit > 0 {
			effectiveLimit = c.MasterLimit
		}

		// V217: Aggressive Mode Priority
		count := effectiveLimit / numReaders
		if c.IsAggressive {
			// V243: Safety - If cache is overfilled, disable aggressive expansion
			if atomic.LoadInt64(&c.filled) > c.capacity {
				count = 1 // Fallback to minimal download
			} else {
				// V218: Aggressive but benevolent (80% rule).
				count = int(float64(effectiveLimit) * 0.8)
			}

			if count < 1 {
				count = 1 // Ensure at least 1 slot
			}
		}

		// count names pieces; what it costs is bytes, and the pieces it pins cannot be evicted.
		count = pieceBudgetCount(count, c.capacity, c.pieceLength)

		if count < 1 {
			count = 1
		}

		// V305: Accumulate priorities in a batch map, apply in a single lock acquisition.
		// Replaces N separate SetPriority() calls (each acquiring cl.lock()) with one.
		batch := make(map[int]torrenttypes.PiecePriority)
		limit := 0
		c.muPriority.Lock()
		for i := readerPos; i < end && i < c.pieceCount && limit < count; i++ {
			if !c.pieces[i].Complete.Load() {
				var prio torrenttypes.PiecePriority
				if i == readerPos {
					prio = torrent.PiecePriorityNow
				} else if i == readerPos+1 {
					prio = torrent.PiecePriorityNext
				} else if i > readerPos && i <= readerRAHPos {
					prio = torrent.PiecePriorityReadahead
				} else if i > readerRAHPos && i <= readerRAHPos+highPriorityWindow {
					if c.localPriority[i] != torrent.PiecePriorityHigh {
						prio = torrent.PiecePriorityHigh
					}
				} else if i > readerRAHPos+highPriorityWindow {
					if c.localPriority[i] != torrent.PiecePriorityNormal {
						prio = torrent.PiecePriorityNormal
					}
				}
				if prio != 0 {
					changed = changed || c.localPriority[i] != prio
					c.localPriority[i] = prio
					batch[i] = prio
				}
				limit++
			}
		}
		// The engine call stays under muPriority: dropPriority (MarkComplete) must not run between
		// the Complete check above and the batch, or the batch would raise a completed piece
		// that nothing clears. Lock order: muReaders, muPriority, then the engine's client lock.
		if len(batch) > 0 {
			c.torrent.SetPiecePriorities(batch)
		}
		c.muPriority.Unlock()
	}
	torr := c.torrent
	c.muReaders.RUnlock()
	// Only a priority that differs from what this cache set before can reorder what the
	// engine wants; a re-set of the same priorities wakes nobody.
	if changed {
		c.scheduleWake(torr)
	}
}

// dropPriority clears the priority this cache set on a piece that has just completed. With a
// storage cap the engine spends the cap on pieces in priority order, complete or not, so a
// priority left on a complete piece keeps the pieces a reader waits for from being requested.
// The engine calls MarkComplete with its client lock released, which SetPriority needs.
func (c *Cache) dropPriority(id int) {
	c.muReaders.RLock()
	torr, closed := c.torrent, c.isClosed.Load()
	c.muReaders.RUnlock()
	if closed || torr == nil {
		return
	}
	c.muPriority.Lock()
	defer c.muPriority.Unlock()
	// Not only ids in localPriority: RequestRange raises pieces to Normal through the engine's
	// DownloadPieces without this cache knowing, and only RAM eviction would clear that.
	delete(c.localPriority, id)
	torr.Piece(id).SetPriority(torrent.PiecePriorityNone)
	c.scheduleWake(torr)
}

// wakePeers asks every peer of the torrent to recompute its requests. The engine does so
// when a priority change alters the set of pieces it wants, but not when it only changes
// their order: a priority or request-order change that leaves the wanted set as it was
// triggers no request update, so a peer with nothing in flight stays idle until the next
// chunk, keepalive or announce. Every priority change this cache makes can be such a
// change, so each ends here. AllowDataUpload is the engine's existing public call that
// does it: Flodni never disallows uploads, so its only effect is the update on each peer.
// A var so tests can see the calls.
var wakePeers = func(t *torrent.Torrent) { t.AllowDataUpload() }

// wakeWindow is how long scheduleWake collects calls before it wakes the peers once. A var
// so tests can shorten it.
var wakeWindow = 20 * time.Millisecond

// scheduleWake asks for one wakePeers call a wakeWindow from now, and absorbs the calls that
// come before it: a completing piece changes priorities up to three times in a row, and a
// wake that fires on the first of them would miss the last. The wake runs on the timer, with
// no cache lock held, because it takes the engine's client lock.
func (c *Cache) scheduleWake(t *torrent.Torrent) {
	if t == nil {
		return
	}
	c.wakeMu.Lock()
	defer c.wakeMu.Unlock()
	if c.wakePending {
		return
	}
	c.wakePending = true
	wake := wakePeers // read here, not on the timer's goroutine
	time.AfterFunc(wakeWindow, func() {
		c.wakeMu.Lock()
		c.wakePending = false
		c.wakeMu.Unlock()
		wake(t)
	})
}

func (c *Cache) isIdInFileBE(ranges []Range, id int) bool {
	// keep 8/16 MB
	FileRangeNotDelete := int64(c.pieceLength)
	if FileRangeNotDelete < 8<<20 {
		FileRangeNotDelete = 8 << 20
	}

	for _, rng := range ranges {
		ss := int(rng.File.Offset() / c.pieceLength)
		se := int((rng.File.Offset() + FileRangeNotDelete) / c.pieceLength)

		es := int((rng.File.Offset() + rng.File.Length() - FileRangeNotDelete) / c.pieceLength)
		ee := int((rng.File.Offset() + rng.File.Length()) / c.pieceLength)

		if id >= ss && id < se || id > es && id <= ee {
			return true
		}
	}
	return false
}

//////////////////
// Reader section
////////

func (c *Cache) NewReader(file *torrent.File) *Reader {
	if c == nil {
		return nil
	}
	return newReader(file, c)
}

func (c *Cache) GetUseReaders() int {
	if c == nil {
		return 0
	}
	return int(c.activeReaders.Load())
}

func (c *Cache) Readers() int {
	if c == nil {
		return 0
	}
	c.muReaders.RLock()
	defer c.muReaders.RUnlock()
	if c.readers == nil {
		return 0
	}
	return len(c.readers)
}

func (c *Cache) CloseReader(r *Reader) {
	c.muReaders.Lock()
	if c.readers == nil || c.isClosed.Load() {
		c.muReaders.Unlock()
		return
	}
	if _, ok := c.readers[r]; ok {
		c.rememberClosed(r) // before Close, which parks the reader
	}
	r.Close()
	if _, ok := c.readers[r]; ok {
		r.mu.Lock()
		r.registered = false
		r.syncActive()
		r.mu.Unlock()
		if r.bounded.Load() {
			c.nBounded.Add(-1)
		} else {
			c.nOpenEnded.Add(-1)
		}
	}
	delete(c.readers, r)
	c.muReaders.Unlock()
	c.goBG(func() {
		c.clearPriority()
	})
}

func (c *Cache) clearPriority() {
	c.muReaders.RLock()
	if c.isClosed.Load() || c.torrent == nil || c.pieces == nil || c.readers == nil {
		c.muReaders.RUnlock()
		return
	}

	ranges := make([]Range, 0)
	for r := range c.readers {
		r.checkReader()
		if r.inUse() {
			ranges = append(ranges, r.getPiecesRange())
		}
	}
	// A reader closed within reconnectGrace keeps its priorities: its replacement is on the way.
	for _, g := range c.liveGraceLocked(c.now()) {
		ranges = append(ranges, g.rng)
	}

	c.muReaders.RUnlock()
	ranges = mergeRange(ranges)

	// V279: Iterate only pieces we explicitly prioritized (~25) instead of all c.pieces (~512).
	// Eliminates O(N_cached) PieceState(rLock) calls. localPriority is our authoritative
	// record of which pieces have non-None priority, so no PieceState() query needed.
	c.muPriority.Lock()
	dropped := false
	for id := range c.localPriority {
		if len(ranges) == 0 || !inRanges(ranges, id) {
			c.torrent.Piece(id).SetPriority(torrent.PiecePriorityNone)
			delete(c.localPriority, id)
			dropped = true
		}
	}
	torr := c.torrent
	c.muPriority.Unlock()
	if dropped {
		c.scheduleWake(torr)
	}
}

func (c *Cache) GetCapacity() int64 {
	if c == nil {
		return 0
	}
	return c.capacity
}
