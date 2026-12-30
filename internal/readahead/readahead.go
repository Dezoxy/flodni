// Package readahead is the sharded chunk cache that sits between the torrent pump and FUSE
// reads. One budget is shared by every stream that is being read.
package readahead

import (
	"context"
	torrstor "flodni/internal/gostorm/torr/storage/torrstor"
	"fmt"
	"github.com/cespare/xxhash/v2"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// staleWindow is how long a path may go without a chunk being read or written before it
// counts as idle: no stream is reading it, so its chunks are the first to go.
const staleWindow = 120 * time.Second

// nearLogEvery is the least time between two "evicted near the player" log lines for one path.
const nearLogEvery = 30 * time.Second

// Why a chunk was evicted over budget, in the order the cache tries them.
const (
	ReasonIdle   = 0 // its path had no access within staleWindow
	ReasonBehind = 1 // entirely behind its stream's player (already consumed)
	ReasonAhead  = 2 // scans, then player chunks outside the fair share, then the rest
	numReasons   = 3
)

// ReasonNames labels the Reason* indexes of EvictionsByReason.
var ReasonNames = [numReasons]string{"idle", "behind", "ahead"}

var filledBytes, evictedBytes atomic.Uint64

// TrafficTotals returns process-wide payload bytes published and removed
// over budget. Invalidation, replacement and idle sweeps are not evictions.
func TrafficTotals() (fill, evicted uint64) {
	return filledBytes.Load(), evictedBytes.Load()
}

type raBuffer struct {
	path           string
	start, end     int64
	data           []byte
	lastAccess     int64
	seq            int64 // write order, for the eviction of a path whose player is unknown
	responsiveOnly bool  // true if written in non-verified mode (responsive shield active)
}

// Config injects what the cache needs from the daemon. Base and Budget are read
// on every use (config can be reloaded, and is not yet loaded when the cache is
// constructed); Base, Budget, Logf and Go are required, PlayerOff is optional.
type Config struct {
	Base   func() int64                     // chunk size (ReadAheadBase), 0 means 16MB
	Budget func() int64                     // total budget in bytes (ReadAheadBudget)
	Logf   func(format string, args ...any) // logger
	Go     func(fn func())                  // panic-safe background goroutine launcher
	// PlayerOff returns the offset a path's player is reading at, false when no player is
	// known (a path with a player is never idle, so a paused viewer keeps its chunks). With
	// two primaries on a path the larger offset wins. It is called with no cache lock held. Without it, or when it says false, a path's
	// chunks are evicted oldest-written first, as for a single unaware stream.
	PlayerOff func(path string) (int64, bool)
	// PlaybackOffsets supersedes PlayerOff when set. Only genuine playback
	// positions get protection. Called without any shard lock.
	PlaybackOffsets func(path string) []int64
	// Displaced receives an unread [start,end) range and its bound source
	// generation after budget eviction. It must not block or reenter eviction.
	Displaced func(path string, generation uint64, start, end int64)
}

// Cache is a 32-shard chunk cache shared by every stream.
//
// Lock order (outermost first): muEvict, then ONE shard lock. No code holds two shard locks,
// and none takes muEvict while holding a shard lock (Put releases its shard before it
// evicts). muContext is a leaf: never held while taking another lock. cfg.PlayerOff, cfg.Go
// and cfg.Logf are never called under a shard lock.
type Cache struct {
	cfg       Config
	shards    [32]*raShard
	shardMask uint64
	used      int64
	pool      chan []byte  // recycled 16MB chunks
	copyBytes atomic.Int64 // backing arrays being copied before publication
	seq       atomic.Int64

	muContext  sync.Mutex
	activePath string // last opened path; only used to notice a change

	// muEvict serializes eviction decisions (Put over budget, the idle sweep) and guards the
	// two fields below.
	muEvict  sync.Mutex
	scratch  map[string]pathStat
	lastNear map[string]time.Time

	// evictions counts chunks Put dropped to stay under budget, by reason; only rises.
	evictions [numReasons]atomic.Int64
	// nearPlayer counts evictions of a chunk inside the player's fair-share window.
	nearPlayer         atomic.Int64
	protectedEvictions atomic.Int64
	nearFloor          int64 // least near-player window; see nearWindow

	pieceLens sync.Map // path → int64 adaptive chunk size (aligned to piece boundary)
}

// SetPieceLen stores the aligned chunk size for path derived from piece length.
// Called at pump start once pieceLen is known; both pump and raCache share this value.
func (c *Cache) SetPieceLen(path string, pl int64) {
	base := int64(c.cfg.Base())
	if base == 0 {
		base = 16 * 1024 * 1024
	}
	if pl <= 0 {
		c.pieceLens.Delete(path)
		return
	}
	if n := base / pl; n > 0 {
		// pl fits within base: use the largest multiple of pl that's <= base, so chunk
		// boundaries always land on piece boundaries.
		c.pieceLens.Store(path, n*pl)
		return
	}
	// pl > base: chunk boundaries coincide with piece boundaries only at multiples of
	// lcm(base, pl) - with power-of-two pl and base (mandatory in BEP52/v2, merely
	// conventional in BEP3/v1, and the default ReadAheadBase) that's simply every
	// (pl/base)-th boundary. ~25% of the library uses non-power-of-two piece lengths
	// (see recycle() below), for which alignment is rarer still. Either way alignment
	// here is best-effort - reads are byte-range based regardless. Stored explicitly
	// (instead of falling through to ChunkSize's own base fallback) so pieceLens always
	// has an entry once pieceLen is known, and re-reads pick up base config changes at
	// pump start.
	c.pieceLens.Store(path, base)
}

// ClearPieceLen forgets the adaptive chunk size for path (pump teardown).
func (c *Cache) ClearPieceLen(path string) {
	c.pieceLens.Delete(path)
}

// ChunkSize returns the adaptive chunk size for path (falls back to ReadAheadBase).
func (c *Cache) ChunkSize(path string) int64 {
	if v, ok := c.pieceLens.Load(path); ok {
		return v.(int64)
	}
	base := int64(c.cfg.Base())
	if base == 0 {
		base = 16 * 1024 * 1024
	}
	return base
}

type raShard struct {
	mu      sync.RWMutex
	buffers map[string]*raBuffer
	total   int64
	fills   map[*Fill]struct{} // outstanding reads only
	sources map[string]*sourceState
	opens   uint64
}

func New(cfg Config) *Cache {
	// Static 32-buffer default: New runs at package init (var raCache),
	// BEFORE config is loaded - Base/Budget read a nil config here, so nothing config-dependent may be
	// touched. The pool is re-anchored to the budget once config exists via
	// AnchorPoolToConfig() (called from main after loading).
	c := &Cache{
		cfg:       cfg,
		shardMask: 31,
		pool:      make(chan []byte, 32), // Cap at 32 chunks (512MB max pool)
		scratch:   make(map[string]pathStat),
		lastNear:  make(map[string]time.Time),
		nearFloor: 32 << 20,
	}
	for i := range c.shards {
		c.shards[i] = &raShard{
			buffers: make(map[string]*raBuffer),
			fills:   make(map[*Fill]struct{}),
			sources: make(map[string]*sourceState),
		}
	}
	return c
}

// AnchorPoolToConfig re-sizes the recycled-buffer pool to the configured budget. Idle buffers
// are only ever needed to absorb eviction/overwrite storms, whose size scales with how much
// live content the budget allows - previously a fixed 32 (512MB max pool) regardless of
// budget: wasteful at 128MB (8 live chunks, 512MB parked), and at 512MB (32 live chunks) the
// 32-cap was 1:1 with live content, leaving no margin for the 32-shard concurrent-pop burst
// (every Put pops one buffer before its eviction recycle lands - with all shards popping
// simultaneously the pool must hold live-count buffers or allocations churn).
// clamp(budget/base*2, 16, 64): 2x live content so the margin holds across the whole range
// (256MB->32, 512MB->64), floor 16 to avoid allocation churn on tiny budgets, ceiling 64 to
// bound parking. The ceiling is nearly free: the pool only ever retains buffers that were
// already allocated, it never pre-allocates.
func (c *Cache) AnchorPoolToConfig() {
	base := c.cfg.Base()
	if base <= 0 {
		base = 16 * 1024 * 1024
	}
	budget := c.cfg.Budget()
	if budget <= 0 {
		budget = 256 * 1024 * 1024
	}
	poolCap := int(budget / base * 2)
	if poolCap < 16 {
		poolCap = 16
	}
	if poolCap > 64 {
		poolCap = 64
	}
	if poolCap == cap(c.pool) {
		return
	}
	c.cfg.Logf("[RaCache] Pool cap anchored to budget: %d buffers (%dMB max, budget %dMB, base %dMB)",
		poolCap, poolCap*int(base)/1024/1024, budget/1024/1024, base/1024/1024)
	c.pool = make(chan []byte, poolCap)
}

func (c *Cache) getShard(path string) *raShard {
	return c.shards[xxhash.Sum64String(path)&c.shardMask]
}

// allocChunk rounds capacity up to base for buffers on the pool path, including adaptive
// chunks. Sizes above base (unexpected for pump chunks) get an exact, unpoolable allocation.
func allocChunk(size, base int64) []byte {
	if size < base {
		return make([]byte, size, base)
	}
	return make([]byte, size)
}

func (c *Cache) recycle(b []byte) {
	chunkSize := int(16 * 1024 * 1024)
	if c.cfg.Base() > 0 {
		chunkSize = int(c.cfg.Base())
	}
	// Match on cap, not len: adaptive chunks (see SetPieceLen) have len < base for torrents
	// whose piece length doesn't divide base evenly (~25% of the library uses non-power-of-two
	// piece lengths), but Put allocates them with cap == base so they stay poolable.
	if cap(b) == chunkSize {
		select {
		case c.pool <- b[:chunkSize]:
		default:
			// Pool full, let GC handle it
		}
	}
}

// MaxCachedOffset returns the highest cached byte end for a given path.
func (c *Cache) MaxCachedOffset(p string) int64 {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	prefix := p + ":"
	var maxEnd int64
	for key, b := range s.buffers {
		if strings.HasPrefix(key, prefix) && b.end > maxEnd {
			maxEnd = b.end
		}
	}
	return maxEnd

}

// RetainedBytes counts resident payload on path with bytes left in [off, limit).
// Even a partly consumed chunk costs its full length until the player passes it:
// eviction releases only whole chunks. Include islands beyond gaps, clip at EOF
// and do not refresh lastAccess. All entries for one path share a shard.
func (c *Cache) RetainedBytes(path string, off, limit int64) int64 {
	if off < 0 || off >= limit {
		return 0
	}
	s := c.getShard(path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var total int64
	for _, b := range s.buffers {
		if b.path == path && b.end >= off && b.start < limit {
			total += min(int64(len(b.data)), limit-b.start)
		}
	}
	return total
}

// CoveredRun returns how many bytes starting at off the cache holds without a gap, up to
// limit (exclusive end), 0 when off itself is not cached. Read only: unlike Covered and Get it
// does not refresh lastAccess, so asking never keeps a chunk alive. It holds one shard read
// lock for at most limit/chunk map lookups.
func (c *Cache) CoveredRun(p string, off, limit int64) int64 {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	pos := off
	for pos < limit {
		b, ok := s.buffers[c.chunkKey(p, pos)]
		if !ok || pos < b.start || pos > b.end {
			break
		}
		pos = b.end + 1
	}
	return max(min(pos, limit)-off, 0)
}

// chunkKey returns a compound key using the per-path adaptive chunk size.
func (c *Cache) chunkKey(path string, offset int64) string {
	return fmt.Sprintf("%s:%d", path, offset/c.ChunkSize(path))
}

// SwitchContext is called when a file is opened. It never drops a chunk of another path that
// is still being read: a path counts as alive while any of its chunks was read or written
// within staleWindow. Only when the opened path changes it sweeps the paths that are idle.
func (c *Cache) SwitchContext(newPath string) {
	c.muContext.Lock()
	pathChanged := newPath != c.activePath
	c.activePath = newPath
	c.muContext.Unlock()

	if pathChanged {
		c.cfg.Go(c.sweepIdle)
	}
}

// Covered reports whether the cache fully covers [off, end] without copying any bytes —
// use this for presence/coverage checks on the hot path; call Get separately only once the
// actual data is needed, to avoid an up-to-16MB defensive copy on every check.
func (c *Cache) Covered(p string, off, end int64) bool {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := c.chunkKey(p, off)
	if b, ok := s.buffers[key]; ok && off >= b.start && off <= b.end {
		if end <= b.end {
			atomic.StoreInt64(&b.lastAccess, time.Now().UnixNano())
			return true
		}
		if b2, ok2 := s.buffers[c.chunkKey(p, end)]; ok2 && b2.start == b.end+1 && b2.end >= end {
			atomic.StoreInt64(&b.lastAccess, time.Now().UnixNano())
			atomic.StoreInt64(&b2.lastAccess, time.Now().UnixNano())
			return true
		}
	}
	return false
}

func (c *Cache) Get(p string, off, end int64) []byte {
	return c.GetSource(p, off, end, nil)
}

// GetSource validates ownership under the same lock as the defensive copy.
func (c *Cache) GetSource(p string, off, end int64, source *Source) []byte {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if source != nil && (source.cache != c || !source.current(s, p)) {
		return nil
	}
	key := c.chunkKey(p, off)
	if b, ok := s.buffers[key]; ok && off >= b.start && off <= b.end {
		atomic.StoreInt64(&b.lastAccess, time.Now().UnixNano())
		if end <= b.end {
			// Defensive copy: pool evicts buffers immediately; sub-slice reference causes use-after-free.
			src := b.data[off-b.start : end-b.start+1]
			out := make([]byte, len(src))
			copy(out, src)
			return out
		}
		// Cross-boundary read: stitch two adjacent chunks to avoid FetchBlock on chunk boundary straddles.
		if b2, ok2 := s.buffers[c.chunkKey(p, end)]; ok2 && b2.start == b.end+1 && b2.end >= end {
			atomic.StoreInt64(&b2.lastAccess, time.Now().UnixNano())
			out := make([]byte, end-off+1)
			n1 := copy(out, b.data[off-b.start:])
			copy(out[n1:], b2.data[:end-b2.start+1])
			return out
		}
	}
	return nil
}

// Exists checks if a chunk is present in cache without allocating.
func (c *Cache) Exists(p string, off int64) bool {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := c.chunkKey(p, off)
	_, found := s.buffers[key]
	return found
}

// CopyTo copies data directly into dest, avoiding an intermediate allocation in the FUSE Read hot path.
func (c *Cache) CopyTo(p string, off, end int64, dest []byte) int {
	return c.CopySourceTo(p, off, end, dest, nil)
}

// CopySourceTo never serves a different file's bytes to a delayed reader.
func (c *Cache) CopySourceTo(p string, off, end int64, dest []byte, source *Source) int {
	s := c.getShard(p)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if source != nil && (source.cache != c || source.path != p || !source.valid(s) || !source.matches()) {
		return 0
	}
	key := c.chunkKey(p, off)
	if b, ok := s.buffers[key]; ok && off >= b.start && off <= b.end {
		atomic.StoreInt64(&b.lastAccess, time.Now().UnixNano())
		if end <= b.end {
			// Fast path: entirely within one chunk.
			src := b.data[off-b.start : end-b.start+1]
			return copy(dest, src)
		}
		// Cross-boundary read: same logic as Get().
		if b2, ok2 := s.buffers[c.chunkKey(p, end)]; ok2 && b2.start == b.end+1 && b2.end >= end {
			atomic.StoreInt64(&b2.lastAccess, time.Now().UnixNano())
			n1 := copy(dest, b.data[off-b.start:])
			n2 := copy(dest[n1:], b2.data[:end-b2.start+1])
			return n1 + n2
		}
	}
	return 0
}

// A path retains its resolved identity only while referenced by an open,
// pump, fill or resident chunk. All fields are protected by its shard lock.
type sourceState struct {
	refs          int
	first, latest uint64
	generation    uint64 // order of the open that installed this file
	file          sourceFile
}

type sourceFile struct {
	hash   string
	fileID int
	size   int64
}

func (s *raShard) hold(path string) *sourceState {
	v := s.sources[path]
	if v == nil {
		v = &sourceState{}
		s.sources[path] = v
	}
	v.refs++
	return v
}

func (s *raShard) dropRef(path string) {
	v := s.sources[path]
	v.refs--
	if v.refs == 0 {
		delete(s.sources, path)
	}
}

// Source captures open order before resolution or other blocking work.
// A later conflicting resolution fences every older writer, including
// handles that have not yet started a fetch.
type Source struct {
	cache *Cache
	path  string
	hint  sourceFile // stub identity while the actual file is unresolved
	state *sourceState
	order uint64
	bound bool
}

func (c *Cache) OpenSource(path, hash string, fileID int, size int64) *Source {
	s := c.getShard(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opens++
	return &Source{cache: c, path: path, hint: sourceFile{hash, fileID, size}, state: s.hold(path), order: s.opens}
}

// Bind installs the resolved file identity. Concurrent same-file opens
// share cached bytes. A delayed older open cannot undo a replacement.
func (o *Source) Bind(hash string, fileID int, size int64) bool {
	s := o.cache.getShard(o.path)
	s.mu.Lock()
	defer s.mu.Unlock()
	v := o.state
	if !o.valid(s) {
		return false
	}
	file := sourceFile{hash, fileID, size}
	if v.latest != 0 && v.file != file {
		if o.bound || o.order < v.latest {
			s.dropRef(o.path)
			o.state = nil
			return false
		}
		o.cache.dropLocked(s, o.path, 0, math.MaxInt64)
		// Pending opens for the same replacement may resolve in either order.
		v.first = v.latest + 1
	}
	if v.latest == 0 || v.file != file {
		v.generation = o.order
	}
	v.latest = max(v.latest, o.order)
	v.file = file
	o.bound = true
	return true
}

func (o *Source) valid(s *raShard) bool {
	return o.state != nil && s.sources[o.path] == o.state && o.order >= o.state.first
}

func (o *Source) current(s *raShard, path string) bool {
	return o.path == path && o.bound && o.valid(s)
}

// A pending handle can use an identified file's RAM only when every
// field of its stub agrees. A torrent alone cannot distinguish siblings.
func (o *Source) matches() bool {
	return o.bound || o.state.latest == 0 ||
		o.hint.hash != "" && o.hint.fileID > 0 && o.hint.size > 0 && o.hint == o.state.file
}

// Stale reports retirement, including an Open still waiting on metadata.
// Writers always verify the source again under the shard lock.
func (o *Source) Stale() bool {
	if o == nil {
		return false
	}
	s := o.cache.getShard(o.path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !o.valid(s) || o.order < o.state.latest && !o.matches()
}

// Generation distinguishes successive files on one path. Reopens of
// the same file share it until retirement, even across a range drop.
func (o *Source) Generation() uint64 {
	s := o.cache.getShard(o.path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !o.current(s, o.path) {
		return 0
	}
	return o.state.generation
}

// Identity snapshots the resolved file and generation together. A pending
// or retired handle cannot identify bytes for another tier of the cache.
func (o *Source) Identity() (hash string, fileID int, size int64, generation uint64) {
	if o == nil {
		return
	}
	s := o.cache.getShard(o.path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !o.current(s, o.path) {
		return
	}
	file := o.state.file
	return file.hash, file.fileID, file.size, o.state.generation
}

// Retain lets a shared pump outlive its creating handle.
func (o *Source) Retain() *Source {
	if o == nil {
		return nil
	}
	s := o.cache.getShard(o.path)
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := *o
	if o.current(s, o.path) {
		o.state.refs++
	} else {
		copy.state = nil
	}
	return &copy
}

func (o *Source) Release() {
	if o == nil {
		return
	}
	s := o.cache.getShard(o.path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.state != nil && s.sources[o.path] == o.state {
		s.dropRef(o.path)
	}
	o.state = nil
}

// Fill guards an in-flight RAM write across invalidation.
// It holds no lock or reference to a pooled buffer during the read.
type Fill struct {
	cache                    *Cache
	path                     string
	start, limit, chunk, seq int64
	progressive              bool
	published                int64 // largest prefix accepted under the shard lock
}

// PrepareFill accepts an aligned, incomplete chunk [start, limit). A demand
// window can extend beyond the chunk. Never truncate it for speculative data.
// On success, defer Release in case the read ends before Publish.
func (c *Cache) PrepareFill(path string, start, limit int64) (*Fill, bool) {
	return c.PrepareSourceFill(path, start, limit, nil)
}

func (c *Cache) PrepareSourceFill(path string, start, limit int64, source *Source) (*Fill, bool) {
	chunk := c.ChunkSize(path)
	if chunk <= 0 || start < 0 || start%chunk != 0 || limit <= start || limit-start > chunk {
		return nil, false
	}
	s := c.getShard(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if source != nil && (source.cache != c || !source.current(s, path)) {
		return nil, false
	}
	var seq int64
	if old := s.buffers[c.chunkKey(path, start)]; old != nil {
		if old.start < start || old.end >= limit || old.start == start && old.end == limit-1 {
			return nil, false
		}
		seq = old.seq
	}
	f := &Fill{cache: c, path: path, start: start, limit: limit, chunk: chunk, seq: seq}
	s.hold(path)
	s.fills[f] = struct{}{}
	return f, true
}

// BeginWrite reserves the whole requested window before I/O, including
// unaligned progressive demand reads. Release after the last callback.
func (c *Cache) BeginWrite(path string, start, limit int64, source *Source) *Fill {
	s := c.getShard(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if start < 0 || limit <= start || source != nil && (source.cache != c || !source.current(s, path)) {
		return nil
	}
	f := &Fill{cache: c, path: path, start: start, limit: limit, progressive: true}
	s.hold(path)
	s.fills[f] = struct{}{}
	return f
}

// Store publishes a growing prefix without consuming the reservation.
func (f *Fill) Store(data []byte) bool {
	return f != nil && f.progressive && len(data) > 0 && int64(len(data)) <= f.limit-f.start &&
		f.cache.put(f.path, f.start, f.start+int64(len(data))-1, data, f, nil)
}

func (s *raShard) forget(f *Fill) {
	if _, ok := s.fills[f]; ok {
		delete(s.fills, f)
		s.dropRef(f.path)
	}
}

// Release abandons an outstanding fill. Safe after Publish or Drop.
func (f *Fill) Release() {
	if f == nil {
		return
	}
	s := f.cache.getShard(f.path)
	s.mu.Lock()
	s.forget(f)
	s.mu.Unlock()
}

// Publish consumes the fill and installs the whole requested range only if
// the key still matches and the read is still wanted after copying the bytes.
func (f *Fill) Publish(ctx context.Context, data []byte) bool {
	if f == nil || f.cache == nil || f.progressive {
		return false
	}
	if int64(len(data)) != f.limit-f.start {
		f.Release()
		return false
	}
	return f.cache.put(f.path, f.start, f.limit-1, data, f, ctx.Done())
}

func (c *Cache) Put(p string, start, end int64, d []byte) {
	c.put(p, start, end, d, nil, nil)
}

func (c *Cache) put(p string, start, end int64, d []byte, fill *Fill, done <-chan struct{}) bool {
	shard := c.getShard(p)
	key := c.chunkKey(p, start)
	dataSize := int64(len(d))

	poolCap := int64(c.cfg.Base())
	if poolCap == 0 {
		poolCap = 16 * 1024 * 1024
	}
	var dataCopy []byte
	// Short fills use their own buffer so they don't retain a full chunk's capacity.
	// Round the comparison point up so a payload below half an odd base also qualifies.
	if dataSize < poolCap/2+poolCap%2 {
		dataCopy = make([]byte, dataSize)
	} else {
		// Reslicing base-size buffers keeps full and adaptive chunks on the same pool path.
		select {
		case buf := <-c.pool:
			if int64(cap(buf)) >= dataSize {
				dataCopy = buf[:dataSize]
			} else {
				// Let GC reclaim a buffer too small for this write.
				dataCopy = allocChunk(dataSize, poolCap)
			}
		default:
			dataCopy = allocChunk(dataSize, poolCap)
		}
	}
	capacity := int64(cap(dataCopy))
	c.copyBytes.Add(capacity)
	copy(dataCopy, d)

	globalLimit := c.cfg.Budget()
	if globalLimit <= 0 {
		globalLimit = 256 * 1024 * 1024 // Fail-safe default
	}
	responsiveOnly := torrstor.IsResponsive()

	shard.mu.Lock()
	c.copyBytes.Add(-capacity)
	if fill != nil {
		_, active := shard.fills[fill]
		old := shard.buffers[key]
		canceled := false
		select {
		case <-done:
			canceled = true
		default:
		}
		changed := !fill.progressive && (c.ChunkSize(p) != fill.chunk ||
			(old == nil && fill.seq != 0) || (old != nil && old.seq != fill.seq))
		if canceled || !active || changed {
			shard.forget(fill)
			shard.mu.Unlock()
			c.recycle(dataCopy)
			return false
		}
	}
	// Account for an overwrite; the new chunk gets a fresh write sequence.
	if old, ok := shard.buffers[key]; ok {
		shard.total -= int64(len(old.data))
		atomic.AddInt64(&c.used, -int64(len(old.data)))
		c.recycle(old.data)
	} else {
		shard.hold(p)
	}
	if fill != nil && !fill.progressive {
		shard.forget(fill)
	}
	fresh := &raBuffer{p, start, end, dataCopy, time.Now().UnixNano(), c.seq.Add(1), responsiveOnly}
	shard.buffers[key] = fresh
	shard.total += dataSize
	added := dataSize
	if fill != nil && fill.progressive {
		added = max(dataSize-fill.published, 0)
		fill.published += added
	}
	filledBytes.Add(uint64(added))
	newUsed := atomic.AddInt64(&c.used, dataSize)
	shard.mu.Unlock()

	if newUsed > globalLimit {
		c.evictOverBudget(fresh, globalLimit)
	}
	return true
}

// pathStat is what one eviction scan learns about a path.
type pathStat struct {
	runs      []playbackRun
	bytes     int64
	lastAcc   int64
	player    int64
	hasPlayer bool
	idle      bool
}

// victim is the best eviction candidate found so far.
type victim struct {
	protected bool
	unread    int64
	reason    int
	st        pathStat
	shard     *raShard
	key       string
	buf       *raBuffer
}

// better reports whether a should be evicted before b (same-reason candidates compare by the
// reason's own rule).
func better(a, b victim, share int64) bool {
	if a.reason != b.reason {
		return a.reason < b.reason
	}
	switch a.reason {
	case ReasonIdle, ReasonBehind:
		// Least recently touched first.
		return atomic.LoadInt64(&a.buf.lastAccess) < atomic.LoadInt64(&b.buf.lastAccess)
	}
	// Ahead: a path with no player (a scan) before a viewer.
	if a.st.hasPlayer != b.st.hasPlayer {
		return !a.st.hasPlayer
	}
	// Prefer a start at or beyond the sampled fair share before comparing
	// holdings. Subtract nonnegative file offsets so player+share cannot
	// overflow. A partly consumed chunk has a negative distance and stays
	// with the closer candidates.
	da, db := a.buf.start-a.st.player, b.buf.start-b.st.player
	if len(a.st.runs) != 0 && len(b.st.runs) != 0 {
		// Once guaranteed prefixes are safe, lend the rest equally
		// by distance from each position, including on the same path.
		if a.protected != b.protected {
			return !a.protected
		}
		if max(da, 0) != max(db, 0) {
			return da > db
		}
		return a.buf.seq < b.buf.seq
	}
	if a.st.hasPlayer && (da >= share) != (db >= share) {
		return da >= share
	}
	if a.st.bytes != b.st.bytes {
		return a.st.bytes > b.st.bytes
	}
	if a.st.hasPlayer {
		return da > db // farthest ahead of its own player
	}
	return a.buf.seq < b.buf.seq // player unknown: oldest written, as for a lone stream
}

// scanPaths fills c.scratch with per-path stats, one shard read lock at a time, then marks
// idle paths and returns the near-player window. A path with a known player is never idle,
// however long it has gone without an access: its viewer may be paused. PlayerOff (no lock
// held) is asked for every path when allPlayers is set, else only for paths whose chunks are
// all old, the ones the answer could still save from being idle. Caller holds muEvict.
func (c *Cache) scanPaths(now int64, limit int64, allPlayers bool) int64 {
	clear(c.scratch)
	for _, s := range c.shards {
		s.mu.RLock()
		for _, b := range s.buffers {
			st := c.scratch[b.path]
			st.bytes += int64(len(b.data))
			if la := atomic.LoadInt64(&b.lastAccess); la > st.lastAcc {
				st.lastAcc = la
			}
			c.scratch[b.path] = st
		}
		s.mu.RUnlock()
	}
	withPlayer := int64(0)
	for path, st := range c.scratch {
		st.idle = now-st.lastAcc > staleWindow.Nanoseconds()
		if allPlayers || st.idle {
			if c.cfg.PlaybackOffsets != nil {
				st.runs = c.playerRuns(path)
				if len(st.runs) > 0 {
					st.player, st.hasPlayer = st.runs[0].off, true
				}
			} else if c.cfg.PlayerOff != nil {
				st.player, st.hasPlayer = c.cfg.PlayerOff(path)
			}
		}
		if st.hasPlayer {
			st.idle = false
			withPlayer += max(1, int64(len(st.runs)))
		}
		c.scratch[path] = st
	}
	if allPlayers && c.cfg.PlaybackOffsets != nil && withPlayer > 0 {
		c.measureRuns(protectionWindow(limit, withPlayer))
	}
	return c.nearWindow(limit, withPlayer)
}

// nearWindow is how far past its player a chunk still counts as "near": the budget split over
// the paths that have a player (never fewer than one), floored at nearFloor (32 MiB, the pump's
// minLeadShare) and at most the budget. This eviction signal is independent of the pump lead cap.
func (c *Cache) nearWindow(limit, withPlayer int64) int64 {
	return max(limit/max(withPlayer, 1), min(c.nearFloor, limit))
}

// removeLocked drops b from s. Caller holds s.mu for writing.
func (c *Cache) removeLocked(s *raShard, key string, b *raBuffer) {
	size := int64(len(b.data))
	s.total -= size
	delete(s.buffers, key)
	s.dropRef(b.path)
	atomic.AddInt64(&c.used, -size)
	c.recycle(b.data)
}

// Drop removes every chunk of path that overlaps [off, end) and reports how many and how many
// bytes. The range is half-open: a chunk ending at off or starting at end stays.
// removeLocked updates the shard and global byte counts and recycles eligible buffers.
// All chunks of a path live in one shard.
// Used when bytes that were cached before their piece was hashed turn out to be bad; the pump
// and the reads fill the range again from the engine.
func (c *Cache) Drop(path string, off, end int64) (chunks int, bytes int64) {
	if end <= off {
		return 0, 0
	}
	s := c.getShard(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.dropLocked(s, path, off, end)
}

// Retire invalidates an entire mount identity, including opens waiting
// for metadata. Drop only invalidates overlapping reads and chunks.
func (c *Cache) Retire(path string) {
	s := c.getShard(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	c.dropLocked(s, path, 0, math.MaxInt64)
	delete(s.sources, path)
}

func (c *Cache) dropLocked(s *raShard, path string, off, end int64) (chunks int, bytes int64) {
	for f := range s.fills {
		if f.path == path && f.start < end && off < f.limit {
			s.forget(f)
		}
	}
	for key, b := range s.buffers {
		if b.path != path || b.end < off || b.start >= end {
			continue
		}
		bytes += int64(len(b.data))
		chunks++
		c.removeLocked(s, key, b)
	}
	return chunks, bytes
}

// evictOverBudget drops idle paths, consumed chunks, then ahead candidates.
// With playback positions even fresh scans and speculative fills compete
// for space. The foreground reader always gets its bytes directly.
// The fair share is a preference, so the cache can still make room when all chunks are near.
func (c *Cache) evictOverBudget(fresh *raBuffer, limit int64) {
	c.muEvict.Lock()
	defer c.muEvict.Unlock()

	for atomic.LoadInt64(&c.used) > limit {
		now := time.Now().UnixNano()
		share := c.scanPaths(now, limit, true)

		var best victim
		found := false
		for _, s := range c.shards {
			s.mu.RLock()
			for key, b := range s.buffers {
				if b == fresh && (c.cfg.PlaybackOffsets == nil || int64(len(fresh.data)) > limit) {
					continue
				}
				st := c.scratch[b.path]
				cand := victim{shard: s, key: key, buf: b, st: st, reason: ReasonAhead}
				if st.idle {
					cand.reason = ReasonIdle
				} else if st.hasPlayer && b.end < st.player {
					cand.reason = ReasonBehind
				}
				if cand.reason == ReasonAhead && len(st.runs) != 0 {
					cand.classifyRun()
				}
				if !found || better(cand, best, share) {
					best, found = cand, true
				}
			}
			s.mu.RUnlock()
		}
		if !found {
			// Only the chunk just written is left: let it persist so a new stream can start.
			c.cfg.Logf("[RaCache] Budget full (%d MB), allowing active chunk to persist for handoff: %s",
				atomic.LoadInt64(&c.used)/(1024*1024), filepath.Base(fresh.path))
			return
		}

		best.shard.mu.Lock()
		if cur, ok := best.shard.buffers[best.key]; !ok || cur != best.buf {
			best.shard.mu.Unlock() // changed since the scan: look again
			continue
		}
		var generation uint64
		if c.cfg.Displaced != nil && best.reason == ReasonAhead && len(best.st.runs) != 0 {
			if source := best.shard.sources[best.buf.path]; source != nil {
				generation = source.generation
			}
		}
		c.removeLocked(best.shard, best.key, best.buf)
		evictedBytes.Add(uint64(len(best.buf.data)))
		best.shard.mu.Unlock()
		c.evictions[best.reason].Add(1)
		if best.protected {
			c.protectedEvictions.Add(1)
		}
		if generation != 0 && best.buf.end < math.MaxInt64 {
			c.cfg.Displaced(best.buf.path, generation, best.unread, best.buf.end+1)
		}

		st := best.st
		if st.hasPlayer && best.buf.start >= st.player && best.buf.start-st.player < share {
			c.nearPlayer.Add(1)
			last, seen := c.lastNear[best.buf.path]
			if !seen || time.Since(last) >= nearLogEvery {
				c.lastNear[best.buf.path] = time.Now()
				c.cfg.Logf("[RaCache] evicted a chunk %d MiB ahead of the player: %s reason=%s",
					(best.buf.start-st.player)/(1024*1024), filepath.Base(best.buf.path), ReasonNames[best.reason])
			}
		}
	}
}

// Stats returns the original payload-only counters.
func (c *Cache) Stats() (int64, int64, int) {
	m := c.MemoryStats()
	return m.PayloadBytes, m.ActiveBytes, m.Entries
}

type MemoryStats struct {
	PayloadBytes, ActiveBytes, BufferBytes, PoolBytes, CopyBytes int64
	Entries                                                      int
}

// MemoryStats samples capacities while visiting entries for the active bytes gauge.
func (c *Cache) MemoryStats() (m MemoryStats) {
	m.PayloadBytes = atomic.LoadInt64(&c.used)
	m.CopyBytes = c.copyBytes.Load()
	// recycle admits only base-capacity buffers. The base is fixed at startup.
	if n := len(c.pool); n > 0 {
		base := c.cfg.Base()
		if base <= 0 {
			base = 16 << 20
		}
		m.PoolBytes = int64(n) * base
	}
	now := time.Now().UnixNano()
	staleThreshold := staleWindow.Nanoseconds()
	for _, shard := range c.shards {
		shard.mu.RLock()
		m.Entries += len(shard.buffers)
		for _, buf := range shard.buffers {
			m.BufferBytes += int64(cap(buf.data))
			if now-atomic.LoadInt64(&buf.lastAccess) < staleThreshold {
				m.ActiveBytes += int64(len(buf.data))
			}
		}
		shard.mu.RUnlock()
	}
	return m
}

// sweepIdle drops every chunk of a path with no access within staleWindow. A path that is
// being read, however old some of its chunks are, is left alone.
func (c *Cache) sweepIdle() {
	c.muEvict.Lock()
	defer c.muEvict.Unlock()

	c.scanPaths(time.Now().UnixNano(), 1, false)
	for _, s := range c.shards {
		s.mu.Lock()
		for key, b := range s.buffers {
			if c.scratch[b.path].idle {
				c.removeLocked(s, key, b)
			}
		}
		s.mu.Unlock()
	}
	for path := range c.lastNear {
		if st, ok := c.scratch[path]; !ok || st.idle {
			delete(c.lastNear, path)
		}
	}
}

// Evictions returns how many chunks Put has dropped to stay under budget since the cache was
// built, over all reasons. Chunks removed by the idle sweep are not counted. Lock-free.
func (c *Cache) Evictions() int64 {
	var n int64
	for i := range c.evictions {
		n += c.evictions[i].Load()
	}
	return n
}

// EvictionsByReason splits Evictions by ReasonIdle, ReasonBehind and ReasonAhead.
func (c *Cache) EvictionsByReason() [numReasons]int64 {
	var out [numReasons]int64
	for i := range c.evictions {
		out[i] = c.evictions[i].Load()
	}
	return out
}

// NearPlayerEvictions counts evictions of a chunk that starts within [player, player + the
// path's fair share) for a path whose player is known: the harmful kind. Lock-free.
func (c *Cache) NearPlayerEvictions() int64 { return c.nearPlayer.Load() }
