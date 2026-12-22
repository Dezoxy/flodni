package warmup

import (
	"context"
	"encoding/json"
	"errors"
	"flodni/internal/flog"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/gostorm/settings"
)

// FileSize is the per-file head cache cap. Set at init from config, default 64 MB.
var FileSize int64 = 64 * 1024 * 1024

// TailWarmupSize is the per-file tail window (V265: Cues/seek index). Set at init.
var TailWarmupSize int64 = 16 * 1024 * 1024

// tailPage is the unit the tail window's start is rounded to: the kernel reads whole
// 4 KiB pages, so a read of the last N bytes of a file whose size is not page-aligned
// starts on the page before size-N, and that page must be in the window.
const tailPage = 4096

// TailStart is where the tail window of a file of this size begins: size minus
// TailWarmupSize rounded down to a 4 KiB boundary, 0 for a file that fits the window.
// The window grows by up to 4095 bytes. Every place that needs the window's start or
// length uses this, so the writers, the readers and the budget agree.
func TailStart(size int64) int64 { return TailStartFor(size, TailWarmupSize) }

// TailStartFor is TailStart for a window of this configured size.
func TailStartFor(size, window int64) int64 {
	if size <= window || window <= 0 {
		return 0
	}
	return (size - window) &^ (tailPage - 1)
}

// legacyTailStart is where a tail window begun before the start was aligned: exactly
// the configured size from the end. Covers written then still load (see loadCoverage).
func legacyTailStart(size int64) int64 { return max(0, size-TailWarmupSize) }

// headBoundaryChunk lets the chunk that starts exactly at FileSize be written in full
// (upstream: instant start serves up to FileSize plus one pump chunk). Index mode turns
// it off so every file costs at most its two windows.
var headBoundaryChunk = true

// persistTails keeps tail files and their coverage across restarts (index mode).
var persistTails = false

// RangeVerified reports whether every piece covering [off, off+n) of a file has passed
// its checksum. Responsive streaming returns bytes before the piece is hashed, so nothing
// is written to SSD until this says so. Wired at startup; nil skips the check.
var RangeVerified func(hash string, fileID int, off, n int64) bool

// ReadVerified copies only bytes that are still resident and verified under
// the engine's piece locks. A miss may leave a partial copy in dst. Discard
// the entire buffer then, without opening a reader. Wired with RangeVerified.
var ReadVerified func(hash string, fileID int, off int64, dst []byte) bool

// RequestPieces asks for the whole pieces under a block that waits for verification, so
// they complete and get hashed. Wired at startup; nil leaves it to the readers.
var RequestPieces func(hash string, fileID int, off, n int64)

// Options configures InitDiskWarmup. An empty Dir keeps upstream's behaviour.
type Options struct {
	QuotaGB int64
	Dir     string // index mode: warmup lives here regardless of UseDisk
	HeadMB  int64
	TailMB  int64
	// TailContext controls independent EnsureTail jobs. A cancelled context
	// excludes new work or stops an admitted job. A nil function allows all.
	TailContext     func(hash string) context.Context
	TailSkipped     func()
	AllocationGuard *AllocationGuard
	VerifyBlocks    bool // publish block checks for verified writes in index mode
	// ReadSizedVerified must match the resident file's size as well as its
	// identity and copy only verified bytes. Required when VerifyBlocks is on.
	ReadSizedVerified func(hash string, fileID int, size, off int64, dst []byte) bool
}

// ErrWarmWorkRemoved marks cancellation due to release removal. Automatic work
// stops for either cancellation cause, but removal is not a cold-policy skip.
var ErrWarmWorkRemoved = errors.New("release removed")

// PolicyCancelled reports whether a context stopped because its policy changed.
func PolicyCancelled(ctx context.Context) bool {
	return ctx != nil && ctx.Err() != nil && !errors.Is(context.Cause(ctx), ErrWarmWorkRemoved)
}

const (
	warmupQuota    int64 = 32 * 1024 * 1024 * 1024 // fallback default 32 GB (overridden by config)
	warmupSuffix         = ".warmup"
	tailSuffix           = ".warmup-tail"    // V265: separate file for tail
	coverSuffix          = ".cover"          // persisted tail coverage, beside its tail file
	denseMarker          = ".dense-migrated" // one-shot marker: head cache rebuilt for the density invariant
	warmupWriteBuf       = 16 * 1024 * 1024  // 16 MB — matches pump chunk size
	handleIdleMax        = 30 * time.Second  // close idle file handles after 30s
	missingTTL           = 10 * time.Second  // negative-cache lifetime, matches sizeCache
	// headReadyFloor is the least covered bytes for a head warmup file to count as
	// warm. A file holding a few bytes is the residue of an aborted attempt (38 bytes
	// in production), and treating it as warm sends Open down the warm path and
	// falsifies any "this title has a warmup" reading.
	headReadyFloor = 1 << 20
)

var diskQuotaGB int64

// DiskWarmup is the global instance, nil when disabled.
var DiskWarmup *DiskWarmupCache

// OnWarmupStateChange, if set, is called synchronously from the single writeWorker goroutine
// when a head warmup starts (active=true, right after the file is created and its first chunk
// written) or completes (active=false) - wired up once at startup (internal/daemon/main.go) to signal the
// anacrolix-torrent fork's Torrent.SetWarmupActive. It runs after the write's locks are
// released, so it may call back into the cache.
// Deliberately synchronous, not polled: WriteChunk() only enqueues onto writeCh and returns
// immediately, so a caller checking IsWarmingUp() right after WriteChunk() returns can race ahead
// of this worker actually processing the write - this callback fires precisely when the state
// itself transitions, eliminating that race by construction.
var OnWarmupStateChange func(hash string, fileID int, active bool)

var warmupDurationBuckets [8]atomic.Int64 // <2s,<5s,<10s,<15s,<30s,<60s,<120s,>=120s

// warmupDurationSumMicros is the sum of every recorded head-fill duration, in microseconds, so
// the buckets plus this sum and their total make a Prometheus histogram.
var warmupDurationSumMicros atomic.Int64

// WarmupDurationBoundsSeconds are the bucket upper bounds in seconds; the eighth bucket is
// everything above the last. The JSON buckets are open on the right (<2s), a histogram's le is
// closed: they differ only for a duration of exactly a bound.
var WarmupDurationBoundsSeconds = []float64{2, 5, 10, 15, 30, 60, 120}

func recordWarmupDuration(d time.Duration) {
	s := d.Seconds()
	idx := 7
	switch {
	case s < 2:
		idx = 0
	case s < 5:
		idx = 1
	case s < 10:
		idx = 2
	case s < 15:
		idx = 3
	case s < 30:
		idx = 4
	case s < 60:
		idx = 5
	case s < 120:
		idx = 6
	}
	warmupDurationBuckets[idx].Add(1)
	warmupDurationSumMicros.Add(d.Microseconds())
}

// WarmupDurationSnapshot returns the per-bucket counts (not cumulative) and the duration sum in
// seconds, for /metrics/prometheus. The three counters are separate atomics, so a scrape taking
// the count from the buckets it read sees a consistent histogram up to one in-flight record.
func WarmupDurationSnapshot() (counts [8]int64, sumSeconds float64) {
	for i := range warmupDurationBuckets {
		counts[i] = warmupDurationBuckets[i].Load()
	}
	return counts, float64(warmupDurationSumMicros.Load()) / 1e6
}

// WarmupDurationBucketCounts returns a snapshot of the bucket counts for /metrics.
func WarmupDurationBucketCounts() [8]int64 {
	var out [8]int64
	for i := range warmupDurationBuckets {
		out[i] = warmupDurationBuckets[i].Load()
	}
	return out
}

// V261: sync.Pool for write buffers — avoids 16MB heap allocs per chunk.
var warmupWritePool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, warmupWriteBuf)
		return &buf
	},
}

var writeBufferBytes atomic.Int64
var writtenBytes atomic.Uint64

// WrittenBytes counts successful head and tail payload writes across the
// process, including rewrites but excluding staging copies and sidecars.
func WrittenBytes() uint64 { return writtenBytes.Load() }

// WriteBufferBytes includes loans while filling, queued and being written.
// Idle sync.Pool entries are invisible and may be dropped by the collector.
func WriteBufferBytes() int64 { return writeBufferBytes.Load() }

func releaseWriteBuffer(buf *[]byte) {
	writeBufferBytes.Add(-int64(cap(*buf)))
	warmupWritePool.Put(buf)
}

type warmupWrite struct {
	hash   string
	fileID int
	buf    *[]byte // pooled buffer pointer — returned to warmupWritePool after write
	len    int     // actual data length within buf
	off    int64
	size   int64 // source size for a verified head, zero for unsized writes
	gen    int64 // captured before verification
	tail   bool  // checked tail write
	ready  bool  // a verification waiter requeued this range
}

// cachedHandle holds an open file descriptor with last-access tracking.
type cachedHandle struct {
	f            *os.File
	lastUsedNano atomic.Int64 // atomic to prevent race with handleReaper
	closed       atomic.Bool  // set by closeHandle before f.Close() so writeWorker can detect stale handles
	readOnly     bool         // opened O_RDONLY: the directory refuses writes, reads still work
}

// V264: sizeEntry stores the cached size of a warmup file with TTL.
type sizeEntry struct {
	size      int64
	updatedAt time.Time
}

// tailSpan is a half-open [start,end) byte range within a tail warmup file.
type tailSpan struct{ start, end int64 }

// V265: tailRange tracks which ranges of a tail warmup file were actually written.
// Writes land at whatever offsets the client probes, so the file is sparse: a single
// watermark would mark unwritten holes as covered, and reading a hole returns zeros
// with err==nil - served to the player as if it were real MKV data.
type tailRange struct {
	mu     sync.Mutex
	ranges []tailSpan // disjoint, merged, sorted by start
	window int64      // length of the tail window; 0 means TailWarmupSize (a short file has less)
	start  int64      // where the window begins in the media file; set with window
	size   int64      // the media file's size, 0 until a write or a restored cover file says
}

// setWindow records the length of the file's tail window, so a file shorter than
// TailWarmupSize can complete, and the file's size, which is what the head's target
// depends on (the head cache does not know it).
func (tr *tailRange) setWindow(start, n, fileSize int64) {
	tr.mu.Lock()
	tr.start = start
	tr.window = n
	tr.size = fileSize
	tr.mu.Unlock()
}

// windowFor returns the start and length of the tail window of a file of fileSize that
// this tracker's bytes are laid out for. It is the aligned window, except for a cover
// written before the start was aligned (exactly TailWarmupSize from the end): its file
// holds the bytes from that start, so it keeps it. That window lacks the aligned
// window's leading page, which a read leaves to the engine; the cover is complete for
// the window it covers.
func (tr *tailRange) windowFor(fileSize int64) (start, length int64) {
	start = TailStart(fileSize)
	tr.mu.Lock()
	if tr.window > 0 && tr.size == fileSize && tr.start == legacyTailStart(fileSize) {
		start = tr.start
	}
	tr.mu.Unlock()
	return start, fileSize - start
}

// fileSize returns the recorded size of the media file, 0 if unknown.
func (tr *tailRange) fileSize() int64 {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.size
}

// snapshot returns the covered bytes and the window length, without any syscall.
func (tr *tailRange) snapshot() (covered, window int64) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, s := range tr.ranges {
		covered += s.end - s.start
	}
	window = tr.window
	if window <= 0 {
		window = TailWarmupSize
	}
	return covered, window
}

// add merges [start,end) into the covered set.
func (tr *tailRange) add(start, end int64) {
	if end <= start {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.ranges = append(tr.ranges, tailSpan{start, end})
	sort.Slice(tr.ranges, func(i, j int) bool { return tr.ranges[i].start < tr.ranges[j].start })
	merged := tr.ranges[:1]
	for _, s := range tr.ranges[1:] {
		last := &merged[len(merged)-1]
		if s.start <= last.end {
			if s.end > last.end {
				last.end = s.end
			}
			continue
		}
		merged = append(merged, s)
	}
	tr.ranges = merged
}

// covers reports whether all of [start,end) was written. Spans are disjoint and merged,
// so a covered request always falls inside a single span.
func (tr *tailRange) covers(start, end int64) bool {
	if end <= start {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	i := sort.Search(len(tr.ranges), func(i int) bool { return tr.ranges[i].end > start })
	return i < len(tr.ranges) && tr.ranges[i].start <= start && tr.ranges[i].end >= end
}

// complete reports full coverage of the tail window.
func (tr *tailRange) complete() bool {
	_, window := tr.snapshot()
	return tr.covers(0, window)
}

// OnWindowsCached, if set, is called when a write through the mount path leaves both of
// a file's windows complete (Dezoxy fork), with the file's size. The hook must touch
// memory only and never block: it is called with no cache lock held, but on whichever
// goroutine wrote the last bytes, the write worker, the index tail worker or a FUSE
// read (WriteTail), so a store write or a wait in it stalls a read. It can fire again
// for a file whose windows are already complete; the receiver dedups. FillWindows
// writes through the primitives and fires nothing: its caller records its own outcome.
var OnWindowsCached func(key FileKey, fileSize int64)

// noteWrite fires OnWindowsCached when the file's windows are complete.
func (d *DiskWarmupCache) noteWrite(hash string, fileID int) {
	hook := OnWindowsCached
	if hook == nil {
		return
	}
	key := FileKey{hash, fileID}
	if ok, size := d.WindowsComplete(key); ok {
		hook(key, size)
	}
}

// DiskWarmupCache persists the first 128MB of each streamed file to SSD.
type DiskWarmupCache struct {
	sharedQuota    atomic.Int64 // positive override published under mu and tailMu
	activeFills    int          // fills admitting or writing windows, under mu
	allocation     *AllocationGuard
	verifyBlocks   bool
	fragments      checkFragments // verified partial blocks, under tailMu
	dir            string
	indexDir       string              // explicit index directory only, never the legacy engine's save path
	headsChecked   int                 // heads the start-up hole check looked at (set once, before the workers run)
	headsHoley     int                 // ...and the ones it dropped
	mu             sync.Mutex          // protects quota enforcement
	totalSize      int64               // V288: Tracked total allocated size of all warmup files in bytes; changes under tailMu
	missing        sync.Map            // path -> time.Time (negative cache for missing files)
	handles        sync.Map            // path -> *cachedHandle (cached file descriptors)
	sizeCache      sync.Map            // V264: path -> sizeEntry (cached file sizes with TTL)
	tailCoverage   sync.Map            // V265: path -> *tailRange (written range tracking)
	tailFills      sync.Map            // path -> true while a sequential tail fill is running
	pendingVerify  sync.Map            // block key -> true while it waits for its pieces to verify
	tailMu         sync.Mutex          // serializes tail writes with each other and with removals
	ledger         map[string]int64    // path -> allocated bytes counted in totalSize; under tailMu (see credit)
	pendingAlloc   map[string]struct{} // ordinary writes awaiting final allocation accounting; under tailMu
	fillAllocExtra map[string]int64    // measured excess for the next rolling admission; under tailMu
	tailQueue      chan tailJob        // index-mode tail fills, one worker
	tailQueueOnce  sync.Once
	tailContext    func(hash string) context.Context
	tailSkipped    func()
	removals       atomic.Int64 // bumped by every removal; a waiter older than one drops its block
	walks          atomic.Int64 // quota walks of the directory; tests count them to prove the low-water mark spares the next head write one
	warmupStarts   sync.Map     // path -> time.Time (STARTING timestamp, for duration histogram)
	lastRead       sync.Map     // FileKey -> *atomic.Int64 (unix nanoseconds of the last cache hit); kept only with the "read" eviction order
	writeCh        chan warmupWrite

	readSizedVerified func(hash string, fileID int, size, off int64, dst []byte) bool
	checked           checkedMemo
}

// InitDiskWarmup creates the global warmup cache if UseDisk is enabled.
var logf = flog.New(os.Stdout, "DiskWarmup", true)

// Start-up log lines operators grep for; tests pin them.
const (
	initialSizeFmt  = "[DiskWarmup] Initial size: %.1fGB (dropped %d stale cache files, %d residues)"
	activeFmt       = "[DiskWarmup] Active — dir=%s quota=%dGB head=%dMB tail=%dMB persistent=%v"
	denseCheckFmt   = "[DiskWarmup] WARNING: %s was missing: checked %d heads for holes, dropped %d (the one-shot density check; never delete that file by hand)"
	corruptCacheFmt = "[DiskWarmup] CORRUPT CACHE detected (Size: %.1fMB > 128MB) for %s. Removing."
)

// StartInfo is what InitDiskWarmup found at start, for the daemon's startup report.
type StartInfo struct {
	LegacyRequested  bool // UseDisk selected the legacy cache, even if its directory failed
	Active           bool
	Dir              string
	InitialSizeBytes int64
	Dropped          int
	Residues         int
	HeadsChecked     int // heads the one-shot density check looked at (0: the check did not run)
	HeadsHoley       int
}

var startInfo atomic.Pointer[StartInfo]

// Started returns the last startup decision without consulting live engine settings.
func Started() StartInfo {
	if p := startInfo.Load(); p != nil {
		return *p
	}
	return StartInfo{}
}

// CorruptRemoved counts cache files removed as corrupt (oversized) since the process
// started.
var CorruptRemoved atomic.Int64

// removeFile deletes a cache or coverage file. A file that stays behind is no
// longer counted by the size accounting, so a failure is logged.
func (d *DiskWarmupCache) removeFile(path string) {
	_ = d.removed(path)
}

// removed unlinks path and reports whether it is gone: a file already missing is gone,
// a failed unlink (read-only directory, a stuck entry) is not, and is logged.
func (d *DiskWarmupCache) removed(path string) bool {
	return removalSucceeded(path, d.removeCacheFile(path))
}

// Keep a directory walk and all its unlinks on the same root, even when
// the cache has no allocation guard to pin the directory across operations.
func (d *DiskWarmupCache) removedAt(root *os.Root, path string) bool {
	name, err := cacheLeaf(d.dir, path)
	if err == nil {
		err = root.Remove(name)
	}
	return removalSucceeded(path, err)
}

func removalSucceeded(path string, err error) bool {
	if err != nil && !os.IsNotExist(err) {
		logf.Info(fmt.Sprintf("[DiskWarmup] remove %s failed: %v", filepath.Base(path), err), "file", filepath.Base(path), "err", err)
		return false
	}
	return true
}

// onParentFilesystem reports whether dir sits on the same device as its parent, the
// sign of an empty mountpoint. Only a hint: a plain directory does too.
func onParentFilesystem(dir string) bool {
	var a, b syscall.Stat_t
	if syscall.Stat(dir, &a) != nil || syscall.Stat(filepath.Dir(filepath.Clean(dir)), &b) != nil {
		return false
	}
	return a.Dev == b.Dev
}

// A startup-only seam for failed directory enumeration, including as root.
var listStartupDir = readCacheDir

func InitDiskWarmup(opts Options) {
	var info StartInfo
	defer func() { startInfo.Store(&info) }()
	if opts.VerifyBlocks {
		DiskWarmup = nil
	}
	if opts.Dir != "" && opts.VerifyBlocks &&
		(opts.HeadMB > MaxCheckWindowBytes>>20 || opts.TailMB > MaxCheckWindowBytes>>20) {
		logf.Warn("[DiskWarmup] verification window too large: cache disabled")
		return
	}
	diskQuotaGB = opts.QuotaGB
	FileSize = 64 * 1024 * 1024
	TailWarmupSize = 16 * 1024 * 1024
	headBoundaryChunk, persistTails = true, false

	if opts.AllocationGuard != nil && opts.Dir == "" {
		return
	}
	var dir string
	if opts.Dir != "" {
		// Index mode (Dezoxy fork): independent of GoStorm's piece storage.
		dir = opts.Dir
		if opts.HeadMB > 0 {
			FileSize = opts.HeadMB << 20
		}
		if opts.TailMB > 0 {
			TailWarmupSize = opts.TailMB << 20
		}
		headBoundaryChunk, persistTails = false, true
	} else {
		for i := 0; i < 15; i++ {
			if settings.BTsets != nil {
				break
			}
			time.Sleep(1 * time.Second)
		}
		if settings.BTsets == nil || !settings.BTsets.UseDisk {
			return
		}
		info.LegacyRequested = true
		dir = settings.BTsets.TorrentsSavePath
	}
	dir, err := cleanCacheDir(dir)
	if err != nil {
		if opts.Dir != "" {
			logf.Warn("[DiskWarmup] WARNING: warmup_dir is not usable: no cache", "dir", opts.Dir)
		}
		return
	}
	// Guarded startup only accepts the already pinned directory. Only an
	// unguarded cache can create its configured or engine-selected directory.
	var root *os.Root
	if guard := opts.AllocationGuard; guard != nil {
		if guard.root == nil || guard.root.Name() != dir || !guard.Snapshot().Available {
			return
		}
		root = guard.root
	} else {
		var existed bool
		root, existed, err = prepareCacheDir(dir)
		if err != nil {
			logf.Warn(fmt.Sprintf("[DiskWarmup] WARNING: warmup_dir %q cannot be created: %v: no cache", dir, err), "dir", dir, "err", err)
			return
		}
		defer func() { _ = root.Close() }()
		if existed && onParentFilesystem(dir) {
			logf.Warn(fmt.Sprintf("[DiskWarmup] WARNING: warmup_dir is not a separate mount (%s shares its parent's filesystem): fine for a plain directory, but an unmounted cache disk looks the same", dir), "dir", dir)
		}
	}
	var indexDir string
	if opts.Dir != "" {
		indexDir = dir
	}

	cache := &DiskWarmupCache{
		allocation:   opts.AllocationGuard,
		verifyBlocks: opts.VerifyBlocks && indexDir != "",
		dir:          dir,
		indexDir:     indexDir,
		writeCh:      make(chan warmupWrite, 32),
		tailContext:  opts.TailContext,
		tailSkipped:  opts.TailSkipped,

		readSizedVerified: opts.ReadSizedVerified,
	}

	if !cache.verifyBlocks {
		DiskWarmup = cache // retain ordinary startup's publication order
	}

	// One-shot migration: head files written before the density invariant may hold holes
	// that read back as zeros, and nothing on disk can tell them apart from dense ones
	// except the holes themselves. A missing marker next to a populated cache therefore
	// checks each head and drops only the ones with holes: dropping every head because a
	// cleanup deleted the marker once cost a deployment its whole cache. A cache that has
	// the marker is not checked at start. An empty or new directory gets the marker with
	// nothing to check.
	migrated := filepath.Join(dir, denseMarker)
	checkHeads := false
	if _, err := root.Lstat(denseMarker); os.IsNotExist(err) {
		entries, rerr := listStartupDir(root)
		if rerr != nil && cache.verifyBlocks {
			logf.Warn("[DiskWarmup] cannot enumerate verified index: cache disabled")
			return
		}
		checkHeads = rerr == nil && len(entries) > 0
		if rerr == nil && len(entries) == 0 {
			cache.writeDenseMarker(migrated)
		}
	}

	total, dropped, residues, err := cache.scanAtStartRoot(root, checkHeads)
	if err != nil {
		if cache.verifyBlocks {
			logf.Warn("[DiskWarmup] cannot enumerate verified index: cache disabled")
			return
		}
		logf.Warn(fmt.Sprintf("[DiskWarmup] WARNING: start-up walk of %s failed: %v: the cache total starts at 0", dir, err), "dir", dir, "err", err)
	} else {
		flog.Printf(logf, initialSizeFmt, float64(total)/(1<<30), dropped, residues)
		info.InitialSizeBytes, info.Dropped, info.Residues = total, dropped, residues
		if checkHeads {
			// A directory with no head in it (a fresh disk's lost+found) has nothing to
			// warn about.
			if cache.headsChecked > 0 {
				flog.Printf(logf, denseCheckFmt, denseMarker, cache.headsChecked, cache.headsHoley)
			}
			cache.writeDenseMarker(migrated)
		}
	}

	if cache.verifyBlocks {
		DiskWarmup = cache
	}
	go cache.writeWorker()
	go cache.handleReaper()

	flog.Printf(logf, activeFmt, dir, opts.QuotaGB, FileSize>>20, TailWarmupSize>>20, persistTails)
	info.Active, info.Dir = true, dir
	info.HeadsChecked, info.HeadsHoley = cache.headsChecked, cache.headsHoley
}

// scanExisting walks the cache at startup. A tail file stays only when persistTails is
// on and its coverage file proves which ranges are real for the current window size;
// otherwise it goes, since the on-disk size of a sparse file proves nothing. With
// checkHeads (the density marker was missing) a head with a hole goes and the rest stay;
// the counts land in headsChecked and headsHoley. A head below the ready floor goes as
// a residue: the reaper only walks open handles, so the backlog left by a previous
// process would otherwise live until quota pressure and keep passing for warm coverage.
func (d *DiskWarmupCache) scanExisting(checkHeads bool) (total int64, dropped, residues int, err error) {
	root, release, err := d.cacheRoot()
	if err != nil {
		return 0, 0, 0, err
	}
	defer release()
	return d.scanExistingRoot(root, checkHeads)
}

func (d *DiskWarmupCache) scanExistingRoot(root *os.Root, checkHeads bool) (total int64, dropped, residues int, err error) {
	dir := d.dir
	allowCleanup := d.allocation == nil || d.allocation.Snapshot().Available
	entries, err := listStartupDir(root)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(dir, name)
		if _, err := cacheLeaf(dir, full); err != nil || !e.Type().IsRegular() {
			continue
		}
		if strings.HasSuffix(name, checksSuffix) {
			continue // handled after media cleanup
		}
		if d.indexDir != "" && d.indexDir == dir && strings.HasPrefix(name, fillStagePrefix) && e.Type().IsRegular() {
			if !allowCleanup || root.Remove(name) != nil {
				if info, err := root.Lstat(name); err == nil && info.Mode().IsRegular() {
					total += d.scanned(full, info)
				}
			}
			continue
		}
		if strings.HasSuffix(name, coverSuffix) {
			tail := strings.TrimSuffix(name, coverSuffix)
			if _, err := cacheLeaf(dir, filepath.Join(dir, tail)); err != nil {
				continue
			}
			if _, serr := root.Lstat(tail); os.IsNotExist(serr) && allowCleanup {
				_ = root.Remove(name) // coverage without its tail file
			}
			continue
		}
		if strings.HasSuffix(name, tailSuffix) {
			if persistTails && d.loadCoverage(root, name, full) {
				if info, ierr := root.Lstat(name); ierr == nil {
					total += d.scanned(full, info)
				}
				continue
			}
			if allowCleanup && root.Remove(name) == nil {
				_ = root.Remove(name + coverSuffix)
				dropped++
			}
			continue
		}
		if checkHeads && strings.HasSuffix(name, warmupSuffix) {
			d.headsChecked++
			holes, herr := rootHeadHasHoles(root, name)
			if herr != nil {
				logf.Info(fmt.Sprintf("[DiskWarmup] head check of %s failed, kept: %v", name, herr), "name", name, "herr", herr)
			} else if holes {
				if !allowCleanup {
					continue
				}
				if rerr := root.Remove(name); rerr != nil {
					logf.Info(fmt.Sprintf("[DiskWarmup] head %s has holes but could not be removed, kept: %v", name, rerr), "name", name, "rerr", rerr)
				} else {
					logf.Info(fmt.Sprintf("[DiskWarmup] dropped %s: it has holes", name), "name", name)
					d.headsHoley++
					dropped++
					continue
				}
			}
		}
		if strings.HasSuffix(name, warmupSuffix) {
			info, ierr := root.Lstat(name)
			if ierr != nil {
				continue
			}
			if info.Size() < headReadyFloor {
				if allowCleanup && root.Remove(name) == nil {
					residues++
				}
				continue
			}
			total += d.scanned(full, info)
			d.sizeCache.Store(full, sizeEntry{size: info.Size(), updatedAt: time.Now()})
		}
	}
	total += d.scanChecks(root, entries, allowCleanup)
	return total, dropped, residues, nil
}

// scanAtStart runs the start-up walk and stores its total, under tailMu: the cache is
// already published and RemoveHash is reachable from the engine API during the walk, so
// the ledger and the absolute total must not change underneath it. Nothing scanExisting
// calls takes tailMu.
func (d *DiskWarmupCache) scanAtStartRoot(root *os.Root, checkHeads bool) (total int64, dropped, residues int, err error) {
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	total, dropped, residues, err = d.scanExistingRoot(root, checkHeads)
	if err == nil {
		atomic.StoreInt64(&d.totalSize, total)
	}
	return total, dropped, residues, err
}

func (d *DiskWarmupCache) scanAtStart(checkHeads bool) (int64, int, int, error) {
	root, release, err := d.cacheRoot()
	if err != nil {
		return 0, 0, 0, err
	}
	defer release()
	return d.scanAtStartRoot(root, checkHeads)
}

// scanned counts a file found by the start-up walk and records it in the ledger. tailMu
// held (scanAtStart), as RemoveHash can run during the walk.
func (d *DiskWarmupCache) scanned(path string, info os.FileInfo) int64 {
	n := allocatedBytes(info)
	if d.ledger == nil {
		d.ledger = map[string]int64{}
	}
	d.ledger[path] = n
	// Published checks are already synced. Do not double the number of
	// ordinary windows awaiting writeback settlement after a restart.
	if info.Mode().IsRegular() && !strings.HasSuffix(path, checksSuffix) {
		d.markAllocationPending(path)
	}
	return n
}

func (d *DiskWarmupCache) handleReaper() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		d.reapIdle(handleIdleMax)
	}
}

// reapIdle closes handles idle longer than max and drops the head files that never
// grew past the ready floor. Without the drop the residue of an aborted attempt (38
// bytes in production) lives until quota pressure, passes for warm coverage, and
// falsifies every "it has a warmup" reading.
func (d *DiskWarmupCache) reapIdle(max time.Duration) {
	cutoff := time.Now().Add(-max).UnixNano()
	d.handles.Range(func(key, val interface{}) bool {
		ch := val.(*cachedHandle)
		if ch.lastUsedNano.Load() < cutoff {
			d.reapHandle(key.(string), ch, cutoff)
		}
		return true
	})
}

// Recheck after any write in progress. Never put a refreshed handle back:
// catch-up may have replaced its inode and published coverage for new bytes.
func (d *DiskWarmupCache) reapHandle(path string, ch *cachedHandle, cutoff int64) {
	d.tailMu.Lock()
	if ch.lastUsedNano.Load() >= cutoff || !d.handles.CompareAndDelete(path, ch) {
		d.tailMu.Unlock()
		return
	}
	ch.closed.Store(true)
	_ = ch.f.Close()
	d.warmupStarts.Delete(path)
	d.tailMu.Unlock()
	d.dropResidue(path)
}

// dropResidue removes a head file that stayed below the ready floor: the shape of an
// aborted attempt, not a warmup worth keeping. Tail files are left alone, since their
// readiness already comes from in-memory coverage instead of file size.
func (d *DiskWarmupCache) dropResidue(path string) {
	if !strings.HasSuffix(path, warmupSuffix) {
		return
	}
	// The unlink and the subtraction are one step under tailMu, like every other change
	// to totalSize: a write landing between them would be subtracted with the file.
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	// A new attempt may have reopened the file since the reaper decided on the old
	// idle handle: unlinking it now would lose the warmup being written.
	if _, ok := d.handles.Load(path); ok {
		return
	}
	fi, err := d.statCacheFile(path)
	if err != nil || fi.Size() >= headReadyFloor {
		return
	}
	d.sizeCache.Delete(path)
	if d.removeCacheFile(path) == nil {
		logf.Info(fmt.Sprintf("[DiskWarmup] DROPPED %s (%.1fKB): incomplete head warmup below the ready floor", filepath.Base(path), float64(fi.Size())/(1<<10)), "file", filepath.Base(path))
		// Written bytes were counted against the quota, so the drop gives them back
		// instead of leaving the drift to the next full walk in enforceQuotaLocked.
		d.debit(path)
		d.dropChecks(path)
	}
	d.missing.Store(path, time.Now())
}

// openHandleFile lets a test simulate a read-only cache directory.
var openHandleFile = (*DiskWarmupCache).openCacheFile

// readOnlyLogged keeps the read-only notice to one per process.
var readOnlyLogged atomic.Bool

func (d *DiskWarmupCache) getHandle(path string) (*cachedHandle, error) {
	if val, ok := d.handles.Load(path); ok {
		ch := val.(*cachedHandle)
		ch.lastUsedNano.Store(time.Now().UnixNano())
		return ch, nil
	}
	readOnly := false
	f, err := openHandleFile(d, path, os.O_RDWR, 0644)
	if err != nil && (errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)) {
		// A read-only cache directory still holds valid heads: serve them, write nothing.
		if f, err = openHandleFile(d, path, os.O_RDONLY, 0); err == nil {
			readOnly = true
			if readOnlyLogged.CompareAndSwap(false, true) {
				logf.Warn("[DiskWarmup] WARNING: the cache directory is read-only: serving reads, no new bytes will be cached")
			}
		}
	}
	if err != nil {
		return nil, err
	}
	ch := &cachedHandle{f: f, readOnly: readOnly}
	ch.lastUsedNano.Store(time.Now().UnixNano())
	if actual, loaded := d.handles.LoadOrStore(path, ch); loaded {
		_ = f.Close() // lost the race; nothing was written through it
		existing := actual.(*cachedHandle)
		existing.lastUsedNano.Store(time.Now().UnixNano())
		return existing, nil
	}
	return ch, nil
}

// replaceHandle makes ch the cached handle of a freshly created file and closes the one
// it displaces, which would otherwise leak its descriptor.
func (d *DiskWarmupCache) replaceHandle(path string, ch *cachedHandle) {
	if old, loaded := d.handles.Swap(path, ch); loaded {
		oc := old.(*cachedHandle)
		oc.closed.Store(true)
		if err := oc.f.Close(); err != nil {
			logf.Info(fmt.Sprintf("[DiskWarmup] close replaced handle %s failed: %v", filepath.Base(path), err), "file", filepath.Base(path), "err", err)
		}
	}
}

func (d *DiskWarmupCache) closeHandle(path string) {
	if val, ok := d.handles.LoadAndDelete(path); ok {
		ch := val.(*cachedHandle)
		ch.closed.Store(true) // mark before Close so writeWorker can detect stale handle
		if err := ch.f.Close(); err != nil {
			logf.Info(fmt.Sprintf("[DiskWarmup] close %s failed: %v", filepath.Base(path), err), "file", filepath.Base(path), "err", err)
		}
	}
	// Aborted warmups (eviction, hash removal, idle close) never reach the
	// completion branch in writeHeadLocked that LoadAndDeletes warmupStarts —
	// clear it here so the entry doesn't leak forever under a rotating cache.
	d.warmupStarts.Delete(path)
}

func (d *DiskWarmupCache) writeWorker() {
	for w := range d.writeCh {
		if w.buf == nil {
			d.processCheckedWrite(w)
			continue
		}
		d.processSizedWrite(w.hash, w.fileID, (*w.buf)[:w.len], w.off, w.size, w.gen)
		releaseWriteBuffer(w.buf)
	}
}

func (d *DiskWarmupCache) WriteChunk(hash string, fileID int, data []byte, off int64) {
	d.WriteSizedChunk(hash, fileID, data, off, 0)
}

// WriteSizedChunk supplies the source size for head checks. In verified mode
// the caller supplies a range only. The worker receives a fresh resident copy.
func (d *DiskWarmupCache) WriteSizedChunk(hash string, fileID int, data []byte, off, fileSize int64) {
	if off > FileSize || d.writeCh == nil {
		return
	}
	if d.verifyBlocks {
		if RangeVerified == nil || off < 0 || off >= fileSize {
			return
		}
		data = data[:min(int64(len(data)), fileSize-off)]
	}
	if !headBoundaryChunk {
		if off >= FileSize {
			return
		}
		if off+int64(len(data)) > FileSize {
			data = data[:FileSize-off]
		}
	}
	n := len(data)
	if d.verifyBlocks {
		d.queueCheckedWrite(warmupWrite{hash: hash, fileID: fileID, off: off, size: fileSize, gen: d.writeGeneration(), len: n})
		return
	}
	if RangeVerified == nil {
		d.queueHead(hash, fileID, off, n, func(dst []byte) bool {
			copy(dst, data)
			return true
		})
		return
	}
	gen := d.writeGeneration()
	d.whenVerified(hash, fileID, off, int64(n), func() {
		d.queueSizedHead(hash, fileID, off, fileSize, gen, n, func(dst []byte) bool {
			return d.copyVerified(hash, fileID, fileSize, off, dst)
		})
	})
}

// queueHead fills the worker's own buffer so neither a pooled read buffer
// nor a second full chunk has to live until the disk write.
func (d *DiskWarmupCache) queueHead(hash string, fileID int, off int64, n int, fill func([]byte) bool) {
	d.queueSizedHead(hash, fileID, off, 0, 0, n, fill)
}

func (d *DiskWarmupCache) queueSizedHead(hash string, fileID int, off, fileSize, gen int64, n int, fill func([]byte) bool) {
	bufPtr := borrowWriteBuffer(n)
	if !fill((*bufPtr)[:n]) {
		releaseWriteBuffer(bufPtr)
		return
	}

	select {
	case d.writeCh <- warmupWrite{hash: hash, fileID: fileID, buf: bufPtr, len: n, off: off, size: fileSize, gen: gen}:
	default:
		writeQueueDrops.Add(1)
		releaseWriteBuffer(bufPtr)
	}
}

func (d *DiskWarmupCache) processWrite(hash string, fileID int, data []byte, off int64) {
	d.processSizedWrite(hash, fileID, data, off, 0, 0)
}

func (d *DiskWarmupCache) processSizedWrite(hash string, fileID int, data []byte, off, fileSize, gen int64) {
	if off > FileSize || gen != d.writeGeneration() {
		return
	}
	// Only truncate chunks that straddle the boundary from below.
	// Chunks starting AT FileSize are written in full (the boundary chunk).
	if off < FileSize && off+int64(len(data)) > FileSize {
		data = data[:FileSize-off]
	}

	path := d.filePath(hash, fileID)

	// Quota enforcement takes d.mu and then tailMu, so it runs before this write takes
	// tailMu. The check is advisory: a file created or removed meanwhile only changes
	// whether eviction ran, never the accounting.
	// Only a chunk at offset 0 can create the file, so only it may make room for it.
	held := false
	if off == 0 && d.cacheFileMissing(path) {
		needed := FileSize
		var proofStage int64
		if d.verifyBlocks {
			target := min(FileSize, fileSize)
			checks := checksFootprint(target)
			if checks == 0 {
				return
			}
			// This write holds one physical stage. The logical quota also
			// needs space to replace the first proof on a later write.
			proofStage = checks + allocationMetadata
			needed = fillBlockEnd(target) + checks
			if target > checkBlockSize && int64(len(data)) < target {
				needed += checks
			}
		}
		if d.allocation != nil {
			if len(data) == 0 {
				return
			}
			finish, ok := d.allocation.reserve(int64(len(data))+tailPage+allocationMetadata+proofStage, true)
			if !ok {
				return
			}
			// Keep the capacity guarantee through victim selection and publication.
			defer finish(false)
			held = true
		}
		var openSkipped bool
		opts := evictOpts{exclude: FileKey{hash, fileID}, trigger: TriggerHeadCreate, openSkipped: &openSkipped}
		var evicted []Eviction
		var room bool
		d.mu.Lock()
		if d.verifyBlocks {
			d.tailMu.Lock()
			if gen == d.removals.Load() && needed <= d.QuotaBytes() {
				evicted, room = d.enforceQuotaBothLocked(needed, opts)
				gen = d.removals.Load() // our own evictions can advance it
			}
			d.tailMu.Unlock()
		} else {
			evicted, room = d.enforceQuotaLocked(needed, opts)
		}
		d.mu.Unlock()
		reportEvictions(evicted) // after the locks: it may write to a database
		// Open files cannot be evicted, so a new head must not grow the cache past the
		// quota beside them. Later chunks find no file and are dropped; the reader is
		// served from the engine.
		if !room {
			if openSkipped {
				logf.Info(fmt.Sprintf("[DiskWarmup] head not cached: open files hold the quota (file %d)", fileID), "hash", hash, "file", fileID)
			}
			if openSkipped || held || d.verifyBlocks {
				return
			}
		}
	}

	var started, completed bool
	if held || d.verifyBlocks {
		write := d.writeWindow
		if held {
			write = d.writeWindowReserved
		}
		d.tailMu.Lock()
		if gen != d.writeGeneration() {
			d.tailMu.Unlock()
			return
		}
		started, completed = d.writeHeadWith(path, off, data, write, held, FileKey{hash, fileID}, fileSize)
		d.tailMu.Unlock()
	} else {
		started, completed = d.writeHeadLocked(path, off, data)
	}
	if started && OnWarmupStateChange != nil {
		OnWarmupStateChange(hash, fileID, true)
	}
	if completed && OnWarmupStateChange != nil {
		OnWarmupStateChange(hash, fileID, false)
	}
	d.noteWrite(hash, fileID)
}

// writeHeadLocked performs the whole head write - checks, create, WriteAt, size
// bookkeeping - under tailMu, the lock RemoveHash and quota eviction hold while they
// unlink and subtract. A removal therefore lands entirely before or after a write: it
// cannot unlink the file under WriteAt, leave a stale size entry behind, or lose the
// bytes this write added to totalSize. Lock order stays d.mu -> tailMu -> per-file;
// nothing here takes d.mu, and the state callbacks run after the caller releases tailMu.
func (d *DiskWarmupCache) writeHeadLocked(path string, off int64, data []byte) (started, completed bool) {
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	return d.writeHead(path, off, data)
}

// writeHead writes a verified head chunk with tailMu held.
func (d *DiskWarmupCache) writeHead(path string, off int64, data []byte) (started, completed bool) {
	return d.writeHeadWith(path, off, data, d.writeWindow, false, FileKey{}, 0)
}

func (d *DiskWarmupCache) writeHeadWith(path string, off int64, data []byte, write windowWriter, held bool, key FileKey, fileSize int64) (started, completed bool) {
	if val, ok := d.sizeCache.Load(path); ok {
		if entry := val.(sizeEntry); entry.size > FileSize {
			return
		}
	} else if fi, err := d.statCacheFile(path); err == nil && fi.Size() > FileSize {
		d.sizeCache.Store(path, sizeEntry{size: fi.Size(), updatedAt: time.Now()})
		return
	}

	// Head files must stay dense: GetAvailableRange reports their on-disk size as
	// contiguous coverage from 0 (pump start offset, warmup gates, ReadAt), and a hole
	// below that size reads back as zeros, not as a short read. A write that would leave
	// one is dropped - the sequential pump rewrites that range in order anyway. A missing
	// file has size 0, so a chunk past offset 0 never (re)creates it.
	prevSize := d.headSize(path)
	if off > prevSize {
		return
	}

	if d.cacheFileMissing(path) {
		// A head file starts at 0. Whatever size the cache still holds for a vanished
		// file is stale; creating the file at off > 0 would hide a hole behind it.
		if off != 0 {
			d.sizeCache.Delete(path)
			return
		}
		d.missing.Delete(path)
		// The new file holds nothing yet: a size entry left by the vanished file would
		// be stored as the new coverage and let a later out-of-order chunk leave a hole.
		prevSize = 0

		f, err := d.openWindow(path, held)
		if err != nil {
			logf.Info(fmt.Sprintf("[DiskWarmup] Error creating file: %v", err), "err", err)
			return
		}
		newCh := &cachedHandle{f: f}
		newCh.lastUsedNano.Store(time.Now().UnixNano())
		d.replaceHandle(path, newCh)
		delete(d.fragments, path)
		d.warmupStarts.Store(path, time.Now())
		logf.Info(fmt.Sprintf("[DiskWarmup] STARTING %s at offset %d", filepath.Base(path), off), "file", filepath.Base(path), "off", off)
		started = true
	}

	ch, err := d.getHandle(path)
	if err != nil {
		return
	}
	if ch.readOnly {
		return
	}
	if ch.closed.Load() {
		logf.Info(fmt.Sprintf("[DiskWarmup] Write skipped: handle closed for %s", filepath.Base(path)), "file", filepath.Base(path))
		return
	}

	// The quota counts allocated blocks: the write credits the file's size after it.
	ch, n, err := write(path, ch, data, off, []tailSpan{{0, prevSize}})
	if err != nil {
		if d.verifyBlocks {
			logf.Warn("[DiskWarmup] verified head write failed")
			return
		}
		logf.Info(fmt.Sprintf("[DiskWarmup] WriteAt error for %s: %v", filepath.Base(path), err), "file", filepath.Base(path), "err", err)
		return
	}

	writtenBytes.Add(uint64(n))
	// The file demonstrably exists now, so no stale negative-cache entry may outlive it.
	d.missing.Delete(path)

	// A write overlapping already-covered bytes must not shrink the recorded coverage.
	currentSize := off + int64(n)
	if currentSize <= prevSize {
		currentSize = prevSize
	}
	// A head is dense, so it holds at least its length; st_blocks may lag the write.
	if _, pending := d.pendingAlloc[path]; pending {
		alloc, _ := fileAllocated(ch.f)
		d.credit(path, max(alloc, currentSize))
	}

	d.sizeCache.Store(path, sizeEntry{size: currentSize, updatedAt: time.Now()})
	if d.verifyBlocks && n > 0 && fileSize > 0 {
		d.recordWindowChecks(key, fileSize, false, ch.f, off, data[:n], held)
	}

	if off+int64(n) >= FileSize {
		if startVal, ok := d.warmupStarts.LoadAndDelete(path); ok {
			recordWarmupDuration(time.Since(startVal.(time.Time)))
		}
		logf.Info(fmt.Sprintf("[DiskWarmup] COMPLETED %s", filepath.Base(path)), "file", filepath.Base(path))
		completed = true
	}
	return
}

// filePath and tailPath keep every cache path inside d.dir: a hash is hex, and Base strips
// any directory part a caller-supplied hash could carry ("../x" stays a name in d.dir).
// A hash with a path element in it names no torrent: it maps to a name that cannot exist.
func (d *DiskWarmupCache) filePath(hash string, fileID int) string {
	if strings.Contains(hash, "..") || strings.ContainsAny(hash, `/\`) {
		hash = invalidHashName
	}
	return filepath.Join(d.dir, filepath.Base(hash+"-"+strconv.Itoa(fileID)+warmupSuffix))
}

func (d *DiskWarmupCache) tailPath(hash string, fileID int) string {
	if strings.Contains(hash, "..") || strings.ContainsAny(hash, `/\`) {
		hash = invalidHashName
	}
	return filepath.Join(d.dir, filepath.Base(hash+"-"+strconv.Itoa(fileID)+tailSuffix))
}

// invalidHashName replaces a hash carrying a path element; never a hex hash.
const invalidHashName = "invalid-hash"

// GetAvailableRange returns the contiguous bytes cached from offset 0. Callers treat the
// result as coverage (pump start offset, warmup gates, ReadAt clamp), which holds only
// because processWrite refuses writes that would leave a hole.
func (d *DiskWarmupCache) GetAvailableRange(hash string, fileID int) int64 {
	path := d.filePath(hash, fileID)
	if val, ok := d.missing.Load(path); ok {
		// The negative cache must expire: a file absent at one Open is routinely created
		// moments later, and a permanent entry hides a complete warmup file for the rest
		// of the process lifetime (headReady false -> slow resolve path on every Open).
		since := time.Since(val.(time.Time))
		if since < missingTTL {
			return 0
		}
		d.missing.Delete(path)
		if fi, err := d.statCacheFile(path); err == nil && fi.Size() > 0 {
			logf.Info(fmt.Sprintf("[DiskWarmup] Negative cache hid an existing warmup file (%.1fMB, %s) for %s", float64(fi.Size())/(1<<20), since.Truncate(time.Second), filepath.Base(path)), "file", filepath.Base(path))
		}
	}

	cached, hadEntry := d.sizeCache.Load(path)
	if hadEntry {
		entry := cached.(sizeEntry)
		if time.Since(entry.updatedAt) < 10*time.Second {
			return entry.size
		}
	}

	fi, err := d.statCacheFile(path)
	if err != nil {
		// Only the entry that was seen: a writer may have stored a newer one since.
		if hadEntry {
			d.sizeCache.CompareAndDelete(path, cached)
			hadEntry = false // gone now: the stat below must not swap an entry that is not there
		}
		// A writer may create the file after the stat above and clear the negative cache
		// before this entry lands, which would hide the new file for missingTTL. Record
		// the miss first, then look again: either the writer's clear comes after this
		// entry, or the second stat sees its file.
		seen := time.Now()
		d.missing.Store(path, seen)
		if fi, err = d.statCacheFile(path); err != nil {
			return 0
		}
		d.missing.CompareAndDelete(path, seen)
	}

	if fi.Size() > FileSize+(16*1024*1024) {
		CorruptRemoved.Add(1)
		short := hash
		if len(short) > 8 {
			short = short[:8] // a caller-supplied hash may be shorter: never slice past it
		}
		flog.Printf(logf, corruptCacheFmt, float64(fi.Size())/(1<<20), short)
		d.removeCorrupt(path)
		return 0
	}

	// The stat above ran without a lock, so a writer may have stored a newer size
	// meanwhile: replace only the entry that was seen, and otherwise believe the writer.
	fresh := sizeEntry{size: fi.Size(), updatedAt: time.Now()}
	if hadEntry {
		if !d.sizeCache.CompareAndSwap(path, cached, fresh) {
			if cur, ok := d.sizeCache.Load(path); ok {
				return cur.(sizeEntry).size
			}
			return 0 // the entry was deleted meanwhile: the file was removed or evicted
		}
	} else if actual, loaded := d.sizeCache.LoadOrStore(path, fresh); loaded {
		return actual.(sizeEntry).size
	}
	return fi.Size()
}

// removeCorrupt unlinks an oversized head file and gives its bytes back to totalSize,
// under tailMu like every other change to it. The size is read again under the lock: a
// removal or a rewrite may have changed the file since the unlocked stat.
func (d *DiskWarmupCache) removeCorrupt(path string) {
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	fi, err := d.statCacheFile(path)
	if err != nil || fi.Size() <= FileSize+(16*1024*1024) {
		return
	}
	d.closeHandle(path)
	d.sizeCache.Delete(path)
	if d.removed(path) {
		d.debit(path)
		d.dropChecks(path)
	}
	d.missing.Store(path, time.Now())
}

// fileAllocated is the allocated size of an open file; ok is false when it cannot be read.
func fileAllocated(f *os.File) (n int64, ok bool) {
	fi, err := f.Stat()
	if err != nil {
		return 0, false
	}
	return allocatedBytes(fi), true
}

// HeadReady reports whether the head warmup covers enough to be worth treating the
// file as warm. GetAvailableRange keeps reporting the raw coverage: the pump and the
// read clamps want the number, the Open decision wants the floor.
func (d *DiskWarmupCache) HeadReady(hash string, fileID int) bool {
	if d == nil {
		return false
	}
	return d.GetAvailableRange(hash, fileID) >= headReadyFloor
}

// TailReady reports whether the whole tail window for hash/fileID is on SSD, i.e. Open
// can serve end-of-file probes without the network. Coverage is tracked in memory only:
// the on-disk size of a sparse file says nothing about which ranges hold real data.
func (d *DiskWarmupCache) TailReady(hash string, fileID int) bool {
	if d == nil {
		return false
	}
	val, ok := d.tailCoverage.Load(d.tailPath(hash, fileID))
	return ok && val.(*tailRange).complete()
}

// tailWindow returns the tail window of the file at path: its start and length in the
// media file, taken from the tracker when there is one.
func (d *DiskWarmupCache) tailWindow(path string, fileSize int64) (start, length int64) {
	if val, ok := d.tailCoverage.Load(path); ok {
		return val.(*tailRange).windowFor(fileSize)
	}
	start = TailStart(fileSize)
	return start, fileSize - start
}

// clipToTail maps a write at absoluteOffset onto the window [start, start+length): the
// offset relative to the window and the part of data inside it, false if none is.
func clipToTail(data []byte, absoluteOffset, start, length int64) (rel int64, clipped []byte, ok bool) {
	if absoluteOffset < start {
		return 0, nil, false
	}
	rel = absoluteOffset - start
	if rel >= length {
		return 0, nil, false
	}
	if rel+int64(len(data)) > length {
		data = data[:length-rel]
	}
	return rel, data, len(data) > 0
}

// tailRangeFor returns the coverage tracker for path, creating it if absent.
func (d *DiskWarmupCache) tailRangeFor(path string) *tailRange {
	if val, ok := d.tailCoverage.Load(path); ok {
		return val.(*tailRange)
	}
	val, _ := d.tailCoverage.LoadOrStore(path, &tailRange{})
	return val.(*tailRange)
}

// headSize returns the bytes currently covered in a head warmup file, 0 when absent.
func (d *DiskWarmupCache) headSize(path string) int64 {
	if val, ok := d.sizeCache.Load(path); ok {
		return val.(sizeEntry).size
	}
	if fi, err := d.statCacheFile(path); err == nil {
		return fi.Size()
	}
	return 0
}

func (d *DiskWarmupCache) ReadAt(hash string, fileID int, buf []byte, off int64) (int, error) {
	if d.ChecksEnabled() {
		return 0, nil // only ReadChecked has the file size and repair context
	}
	if off > FileSize {
		return 0, nil
	}
	path := d.filePath(hash, fileID)

	ch, err := d.getHandle(path)
	if err != nil {
		return 0, nil
	}

	availSize := d.GetAvailableRange(hash, fileID)
	if off >= availSize {
		return 0, nil
	}

	if avail := availSize - off; int64(len(buf)) > avail {
		buf = buf[:avail]
	}

	n, err := ch.f.ReadAt(buf, off)
	if readLostToClose(ch, err) {
		return 0, nil
	}
	// buf was cut to the recorded size, so a read that still comes back short with EOF found
	// the file shorter than the record: DropRange cut it (or an eviction truncated it) after
	// the size check above. A short success would be zero-filled by FUSE and cached by the
	// kernel; it is a miss, as when the handle is lost, and the caller goes to the engine.
	if n < len(buf) && errors.Is(err, io.EOF) {
		return 0, nil
	}
	if n > 0 {
		d.noteRead(hash, fileID)
	}
	return n, err
}

// readLostToClose reports whether a read through ch raced the handle's close: an
// eviction, a removal or the idle reaper closed it after the reader took it from
// getHandle. Such a read is a cache miss, so the caller goes to the engine. Whatever the
// read returned is dropped, however many bytes: the file may be gone or replaced, and a
// miss is always correct. Any other error is the caller's to see.
func readLostToClose(ch *cachedHandle, err error) bool {
	return ch.closed.Load() || errors.Is(err, os.ErrClosed)
}

func (d *DiskWarmupCache) WriteTail(hash string, fileID int, data []byte, absoluteOffset, fileSize int64) {
	gen := d.writeGeneration()
	if d.verifyBlocks {
		d.queueCheckedWrite(warmupWrite{hash: hash, fileID: fileID, off: absoluteOffset, size: fileSize, gen: gen, len: len(data), tail: true})
		return
	}
	write := func(buf []byte) {
		if d.writeTailAtGeneration(hash, fileID, buf, absoluteOffset, fileSize, gen) {
			d.noteWrite(hash, fileID)
		}
	}
	if RangeVerified == nil {
		write(data)
		return
	}
	n := int64(len(data))
	d.whenVerified(hash, fileID, absoluteOffset, n, func() {
		buf := make([]byte, n)
		if d.copyVerified(hash, fileID, fileSize, absoluteOffset, buf) {
			write(buf)
		}
	})
}

// writeTail stores a tail write that already passed the verification gate.
func (d *DiskWarmupCache) writeTail(hash string, fileID int, data []byte, absoluteOffset, fileSize int64) {
	d.writeTailAtGeneration(hash, fileID, data, absoluteOffset, fileSize, d.writeGeneration())
}

func (d *DiskWarmupCache) writeTailAtGeneration(hash string, fileID int, data []byte, absoluteOffset, fileSize, gen int64) bool {
	// One tail write at a time, and never beside a removal: two creators would truncate
	// each other's bytes while both record them as covered (Dezoxy fork).
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	if gen != d.writeGeneration() {
		return false
	}
	d.writeTailLocked(hash, fileID, data, absoluteOffset, fileSize)
	return true
}

// writeTailLocked writes a verified tail chunk with tailMu held.
func (d *DiskWarmupCache) writeTailLocked(hash string, fileID int, data []byte, absoluteOffset, fileSize int64) {
	d.writeTailWith(hash, fileID, data, absoluteOffset, fileSize, d.writeWindow, false)
}

func (d *DiskWarmupCache) writeTailWith(hash string, fileID int, data []byte, absoluteOffset, fileSize int64, write windowWriter, held bool) {
	path := d.tailPath(hash, fileID)
	tailStart, tailLen := d.tailWindow(path, fileSize)
	relOffset, clipped, ok := clipToTail(data, absoluteOffset, tailStart, tailLen)
	if !ok {
		return
	}

	tr := d.tailRangeFor(path)
	tr.setWindow(tailStart, tailLen, fileSize)
	if tr.complete() {
		return
	}

	if d.cacheFileMissing(path) {
		d.missing.Delete(path)

		f, err := d.openWindow(path, held)
		if err != nil {
			return
		}
		// A new file holds nothing yet: coverage from a removed predecessor must not
		// carry over, in memory or on disk.
		d.tailCoverage.Delete(path)
		d.removeFile(path + coverSuffix)
		// ...and the new file takes the aligned window, whatever the old one had.
		tailStart = TailStart(fileSize)
		tailLen = fileSize - tailStart
		if relOffset, clipped, ok = clipToTail(data, absoluteOffset, tailStart, tailLen); !ok {
			_ = f.Close()
			return
		}
		tr = d.tailRangeFor(path)
		tr.setWindow(tailStart, tailLen, fileSize)
		tailCh := &cachedHandle{f: f}
		tailCh.lastUsedNano.Store(time.Now().UnixNano())
		d.replaceHandle(path, tailCh)
		delete(d.fragments, path)
		logf.Info(fmt.Sprintf("[DiskWarmup] TAIL STARTING %s at relOffset %d", filepath.Base(path), relOffset), "file", filepath.Base(path), "rel_offset", relOffset)
	}

	ch, err := d.getHandle(path)
	if err != nil {
		return
	}
	if ch.readOnly {
		return
	}
	if ch.closed.Load() {
		logf.Info(fmt.Sprintf("[DiskWarmup] Write skipped (tail): handle closed for %s", filepath.Base(path)), "file", filepath.Base(path))
		return
	}

	// The quota counts allocated blocks, as the startup walk does, so a write credits the
	// file's size after it: a rewrite of covered bytes adds nothing, and the holes of the
	// sparse file add nothing until they are written.
	// Tail growth is counted here but not enforced: the quota is enforced on the next
	// head creation, so a background tail write never evicts anything itself.
	// tailMu keeps the spans stable while staging. Readers may still check
	// existing coverage while the staged file is being copied and synced.
	tr.mu.Lock()
	spans := tr.ranges
	tr.mu.Unlock()
	ch, n, err := write(path, ch, clipped, relOffset, spans)
	if n <= 0 {
		return
	}
	if err == nil {
		writtenBytes.Add(uint64(n))
	}
	tr.add(relOffset, relOffset+int64(n))
	d.sizeCache.Store(path, sizeEntry{size: relOffset + int64(n), updatedAt: time.Now()})
	_, pending := d.pendingAlloc[path]
	// Stage data is already synced, but its rename must also be durable before a
	// new sidecar can vouch for ranges absent from the previous inode.
	synced := persistTails && (pending || d.syncFillDirectory()) &&
		d.saveCoverage(ch.f, path, tailStart, tailLen, tr, held)
	if pending {
		covered, _ := tr.snapshot()
		alloc, ok := fileAllocated(ch.f)
		d.credit(path, max(alloc, covered)) // st_blocks may lag: never below the bytes written
		if synced && ok {
			delete(d.pendingAlloc, path)
		}
	}
	if d.verifyBlocks && err == nil {
		d.recordWindowChecks(FileKey{hash, fileID}, fileSize, true, ch.f, relOffset, clipped[:n], held)
	}
}

func (d *DiskWarmupCache) ReadTail(hash string, fileID int, buf []byte, absoluteOffset, fileSize int64) (int, error) {
	if d.ChecksEnabled() {
		return 0, nil
	}
	path := d.tailPath(hash, fileID)
	tailStart, tailLen := d.tailWindow(path, fileSize)
	if absoluteOffset < tailStart {
		return 0, nil
	}
	relOffset := absoluteOffset - tailStart

	// Clamp to the tail window: a buffer overhanging EOF still hits if the bytes it can
	// actually return were written.
	readEnd := relOffset + int64(len(buf))
	if readEnd > tailLen {
		readEnd = tailLen
	}

	// Miss unless this exact range was written. No fallback on the file's on-disk size:
	// the file is sparse, and an unwritten hole reads back as zeros, not as a short read.
	val, ok := d.tailCoverage.Load(path)
	if !ok || !val.(*tailRange).covers(relOffset, readEnd) {
		return 0, nil
	}

	ch, err := d.getHandle(path)
	if err != nil {
		return 0, nil
	}

	n, err := ch.f.ReadAt(buf, relOffset)
	if readLostToClose(ch, err) {
		return 0, nil
	}
	if n > 0 {
		d.noteRead(hash, fileID)
	}
	return n, err
}

func (d *DiskWarmupCache) RemoveHash(hash string) {
	d.removeHashFiles(hash)
	if OnHashRemoved != nil {
		OnHashRemoved(hash) // after tailMu: it may write to a database
	}
}

// OnHashRemoved, if set, is called after RemoveHash deleted a torrent's cache files, so
// the state kept per file (played, evicted) follows the torrent out of the library.
var OnHashRemoved func(hash string)

func (d *DiskWarmupCache) removeHashFiles(hash string) {
	if d.allocation != nil && !d.allocation.Snapshot().Available {
		if d.verifyBlocks {
			// Invalidate queued writes even when cleanup must wait. The
			// cache-wide generation can also discard unrelated chunks.
			d.tailMu.Lock()
			d.removals.Add(1)
			d.tailMu.Unlock()
		}
		return
	}
	d.tailMu.Lock()
	defer d.tailMu.Unlock()
	d.removals.Add(1)
	root, release, err := d.cacheRoot()
	var entries []os.DirEntry
	if err == nil {
		defer release()
		entries, err = readCacheDir(root)
	}
	if err != nil {
		logf.Warn(fmt.Sprintf("[DiskWarmup] removal walk of %s failed: %v: nothing removed", d.dir, err), "dir", d.dir, "err", err)
		return
	}
	prefix := hash + "-"
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, prefix) && (strings.HasSuffix(name, warmupSuffix) || strings.HasSuffix(name, tailSuffix)) {
			stem, head := strings.CutSuffix(name, warmupSuffix)
			if !head {
				stem = strings.TrimSuffix(name, tailSuffix)
			}
			key := splitCacheName(stem)
			if d.indexDir != "" && (!e.Type().IsRegular() || key.Hash != hash || key.FileIdx < 0 || stem != hash+"-"+strconv.Itoa(key.FileIdx)) {
				continue
			}
			fullPath := filepath.Join(d.dir, name)

			d.closeHandle(fullPath)
			d.sizeCache.Delete(fullPath)
			d.tailCoverage.Delete(fullPath)
			if d.removedAt(root, fullPath) {
				d.debit(fullPath)
			}
			_ = d.removedAt(root, fullPath+coverSuffix)
			d.lastRead.Delete(key)
		}
	}
	// Include orphans from earlier failed unlinks, regardless of entry order.
	for _, e := range entries {
		name := e.Name()
		if len(hash) == 40 && strings.HasPrefix(name, prefix) && d.removeChecksAt(root, name) {
			d.debit(filepath.Join(d.dir, name))
		}
	}
}

// QuotaBytes returns this cache's current rolling limit, including any loan.
func (d *DiskWarmupCache) QuotaBytes() int64 {
	if d != nil {
		if limit := d.sharedQuota.Load(); limit > 0 {
			return limit
		}
	}
	return quotaBytes()
}

func quotaBytes() int64 {
	if diskQuotaGB > 0 {
		return diskQuotaGB * 1024 * 1024 * 1024
	}
	return warmupQuota
}

// Counters for /metrics/prometheus. They count since the process started, and only
// quota eviction moves the eviction ones: RemoveHash, dropResidue and the corrupt
// file removal are not evictions.
var (
	evictedHeads, evictedHeadBytes        atomic.Int64
	evictedTails, evictedTailBytes        atomic.Int64
	catchupEvictions, catchupEvictedBytes atomic.Int64
	// writeQueueDrops counts head chunks dropped because writeCh was full.
	writeQueueDrops atomic.Int64
)

// Stats is a snapshot of the process-wide warmup counters.
type Stats struct {
	QuotaBytes                 int64
	EvictedHeads, EvictedTails int64
	EvictedHeadBytes           int64
	EvictedTailBytes           int64
	CatchupEvictions           int64
	CatchupEvictedBytes        int64
	WriteQueueDrops            int64
}

// CounterStats returns the process-wide counters; they exist whether or not the
// cache is enabled.
func CounterStats() Stats {
	return Stats{
		QuotaBytes:          DiskWarmup.QuotaBytes(),
		EvictedHeads:        evictedHeads.Load(),
		EvictedTails:        evictedTails.Load(),
		EvictedHeadBytes:    evictedHeadBytes.Load(),
		EvictedTailBytes:    evictedTailBytes.Load(),
		CatchupEvictions:    catchupEvictions.Load(),
		CatchupEvictedBytes: catchupEvictedBytes.Load(),
		WriteQueueDrops:     writeQueueDrops.Load(),
	}
}

// TrackedBytes is the running total the quota is checked against, in allocated
// bytes. It is approximate (the filesystem may allocate after a write), and the
// eviction walk resyncs it from the disk. Safe on a nil receiver.
func (d *DiskWarmupCache) TrackedBytes() int64 {
	if d == nil {
		return 0
	}
	return atomic.LoadInt64(&d.totalSize)
}

// TailFetch fetches bytes from the torrent. Wired at startup to the native bridge: the
// warmup package cannot import it, so the dependency is injected like OnWarmupStateChange.
var TailFetch func(hash string, fileID int, off int64, buf []byte) (int, error)

const tailFillChunk = 1024 * 1024 // per-request size of the sequential fill

// tailFillPacing spaces out the fill so it stays a background trickle; a var so tests
// don't have to wait it out.
var tailFillPacing = 250 * time.Millisecond

// EnsureTail fills the whole tail window sequentially in the background so TailReady can
// actually become true. Opportunistic WriteTail only records the ranges a client happened
// to probe, which leaves the MKV Cues index one network round trip away on every open.
//
// Call this only while the file is idle (playback stopped): piece requests at the end of a
// partially downloaded file compete with the sequential download front and stall the
// playhead (observed 2026-08-12).
func (d *DiskWarmupCache) EnsureTail(hash string, fileID int, fileSize int64) {
	if d == nil || hash == "" || fileSize <= 0 {
		return
	}
	if (persistTails && !d.hasVerifiedSource()) || (!persistTails && TailFetch == nil) {
		return
	}
	job := tailJob{hash: hash, fileID: fileID, fileSize: fileSize, gen: d.writeGeneration()}
	if d.tailContext != nil {
		job.context = d.tailContext(hash)
	}
	if d.tailBlocked(job) {
		return
	}
	if d.TailReady(hash, fileID) {
		return
	}
	path := d.tailPath(hash, fileID)
	job.path = path
	if _, busy := d.tailFills.LoadOrStore(path, true); busy {
		return
	}
	if persistTails {
		d.queueIndexTail(job)
		return
	}

	go func() {
		defer d.tailFills.Delete(path)

		tailStart, tailLen := d.tailWindow(path, fileSize)
		tr := d.tailRangeFor(path)
		tr.setWindow(tailStart, tailLen, fileSize)

		started := time.Now()
		var fetched int64
		buf := make([]byte, tailFillChunk)
		for rel := int64(0); rel < tailLen; {
			if d.tailBlocked(job) {
				return
			}
			end := rel + tailFillChunk
			if end > tailLen {
				end = tailLen
			}
			if tr.covers(rel, end) {
				rel = end
				continue
			}
			n, err := TailFetch(hash, fileID, tailStart+rel, buf[:end-rel])
			if d.tailBlocked(job) {
				return
			}
			if err != nil || n <= 0 {
				logf.Info(fmt.Sprintf("[DiskWarmup] Tail fill stopped at %.1f/%.1fMB for %s: %v", float64(rel)/(1<<20), float64(tailLen)/(1<<20), filepath.Base(path), err), "file", filepath.Base(path), "err", err)
				return
			}
			d.WriteTail(hash, fileID, buf[:n], tailStart+rel, fileSize)
			fetched += int64(n)
			rel += int64(n)
			time.Sleep(tailFillPacing)
		}
		if d.TailReady(hash, fileID) {
			logf.Info(fmt.Sprintf("[DiskWarmup] TAIL COMPLETE %s (%.1fMB fetched in %s)", filepath.Base(path), float64(fetched)/(1<<20), time.Since(started).Truncate(time.Second)), "file", filepath.Base(path))
		}
	}()
}

// tailFillRunning reports whether a sequential fill is in flight (test helper).
func (d *DiskWarmupCache) tailFillRunning(hash string, fileID int) bool {
	_, busy := d.tailFills.Load(d.tailPath(hash, fileID))
	return busy
}

// Verification gate (Dezoxy fork). Responsive reads hand out bytes before their piece is
// hashed; a block written to SSD before that could be a corrupt copy served on every
// later open. A block whose pieces are not verified yet waits in the background and is
// written once they are, or dropped.
// A waiter holds no data (it re-reads the range once verified), so a scan burst of a
// few hundred files fits.
const verifyWaiters = 1024

var verifySlots = make(chan struct{}, verifyWaiters)

// How often and how long an unverified block waits for its pieces. Vars so tests don't
// wait them out.
var (
	verifyPollInterval = 500 * time.Millisecond
	verifyWaitMax      = 60 * time.Second
)

// whenVerified schedules a fresh resident copy, now or when the pieces
// complete. A caller's responsive bytes may predate a failed hash and
// repair even on the immediate path. Never retain them in a waiter.
func (d *DiskWarmupCache) whenVerified(hash string, fileID int, off, n int64, write func()) {
	check := RangeVerified
	if !d.hasVerifiedSource() || n <= 0 {
		return
	}
	if check(hash, fileID, off, n) {
		write()
		return
	}
	d.awaitVerification(hash, fileID, off, n, d.removals.Load(), false, write)
}

func (d *DiskWarmupCache) awaitVerification(hash string, fileID int, off, n, gen int64, tail bool, write func()) {
	check := RangeVerified
	key := hash + "-" + strconv.Itoa(fileID) + "@" + strconv.FormatInt(off, 10) + "+" + strconv.FormatInt(n, 10)
	if tail {
		key += ":tail"
	}
	if d.verifyBlocks {
		// A replacement can request the same range while the old waiter exits.
		key += ":" + strconv.FormatInt(gen, 10)
	}
	if _, busy := d.pendingVerify.LoadOrStore(key, true); busy {
		return
	}
	select {
	case verifySlots <- struct{}{}:
	default:
		d.pendingVerify.Delete(key)
		return // a scan burst: the next open fetches it again
	}
	poll, wait, request := verifyPollInterval, verifyWaitMax, RequestPieces
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf.Info(fmt.Sprintf("[DiskWarmup] verify waiter panicked: %v", r), "r", r)
			}
			<-verifySlots
			d.pendingVerify.Delete(key)
		}()
		if d.verifyBlocks && d.removals.Load() != gen {
			return
		}
		if request != nil { // off the read path: it takes the client lock
			request(hash, fileID, off, n)
		}
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			time.Sleep(poll)
			if d.verifyBlocks && d.removals.Load() != gen {
				return
			}
			if !check(hash, fileID, off, n) {
				continue
			}
			if d.removals.Load() != gen {
				return // the file was removed or evicted meanwhile; don't resurrect it
			}
			write()
			return
		}
		atomic.AddInt64(&unverifiedDrops, 1)
	}()
}

// unverifiedDrops counts blocks never written because their pieces did not verify in time.
var unverifiedDrops int64

// UnverifiedDrops returns that count for /metrics and logs.
func UnverifiedDrops() int64 { return atomic.LoadInt64(&unverifiedDrops) }

// coverFile is the persisted coverage of one tail file. TailStart and TailLen pin the
// window it was written for: a different tail size or file size makes it meaningless.
type coverFile struct {
	TailStart int64      `json:"tail_start"`
	TailLen   int64      `json:"tail_len"`
	Spans     [][2]int64 `json:"spans"`
}

// saveCoverage makes the tail's written ranges durable: the data first, then the
// coverage that vouches for it, replaced atomically.
func (d *DiskWarmupCache) saveCoverage(f *os.File, path string, tailStart, tailLen int64, tr *tailRange, held bool) (synced bool) {
	// Snapshot first, then sync: every range in the snapshot was written before the sync,
	// so the cover never vouches for bytes still in the page cache.
	tr.mu.Lock()
	cf := coverFile{TailStart: tailStart, TailLen: tailLen}
	for _, sp := range tr.ranges {
		cf.Spans = append(cf.Spans, [2]int64{sp.start, sp.end})
	}
	tr.mu.Unlock()
	if err := f.Sync(); err != nil {
		return false
	}
	raw, err := json.Marshal(cf)
	if err != nil {
		return true
	}
	if d.allocation != nil && len(raw) > allocationCoverageMax {
		return true
	}
	finish, ok := d.allocation.reserveMedia(int64(len(raw)), held)
	if !ok {
		return true
	}
	settled := false
	defer func() { finish(settled) }()
	var cover *os.File
	var tmp string
	if d.verifyBlocks {
		// A predictable temporary name could already alias another file.
		cover, tmp, err = d.createStage()
	} else {
		tmp = path + coverSuffix + ".tmp"
		cover, err = d.openCacheFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	}
	if err != nil {
		return true
	}
	_, err = cover.Write(raw)
	closeErr := cover.Close()
	if err != nil || closeErr != nil || d.renameCacheFile(tmp, path+coverSuffix) != nil {
		if d.verifyBlocks {
			settled = d.removeCheckedStage(tmp, fillBlockEnd(int64(len(raw))))
		} else {
			settled = d.removeCacheFile(tmp) == nil
		}
	}
	return true
}

// loadCoverage restores a tail file's coverage from its .cover file. It refuses one
// written for another window size, or one claiming bytes the file does not hold.
func (d *DiskWarmupCache) loadCoverage(root *os.Root, name, path string) bool {
	cover, err := openCacheLeaf(root, name+coverSuffix, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer func() { _ = cover.Close() }()
	raw, err := io.ReadAll(cover)
	if err != nil {
		return false
	}
	var cf coverFile
	if json.Unmarshal(raw, &cf) != nil || cf.TailLen <= 0 || cf.TailStart < 0 {
		return false
	}
	// The window this build would write for that file size, or the exact one from the
	// end that earlier builds wrote (a deployment's covers are in that format; they keep
	// loading and lack only the aligned window's leading page).
	size := cf.TailStart + cf.TailLen
	if cf.TailStart != TailStart(size) && !(cf.TailLen == TailWarmupSize && cf.TailStart == legacyTailStart(size)) {
		return false
	}
	fi, err := root.Lstat(name)
	if err != nil {
		return false
	}
	tr := &tailRange{window: cf.TailLen, start: cf.TailStart, size: size}
	for _, sp := range cf.Spans {
		if sp[0] < 0 || sp[1] <= sp[0] || sp[1] > cf.TailLen || sp[1] > fi.Size() {
			return false
		}
		tr.add(sp[0], sp[1])
	}
	if len(tr.ranges) == 0 {
		return false
	}
	d.tailCoverage.Store(path, tr)
	return true
}

// Index-mode tail fills (Dezoxy fork). A library scan opens hundreds of files in
// seconds; filling every tail at once pulls more pieces than the engine's RAM cache
// holds, and a piece evicted before it verifies leaves a hole. One worker fills one
// window at a time: request its whole pieces, wait until they verify, write it whole.

type tailJob struct {
	path, hash string
	fileID     int
	fileSize   int64
	gen        int64
	context    context.Context
}

const tailQueueLen = 8192

func (d *DiskWarmupCache) queueIndexTail(job tailJob) {
	d.tailQueueOnce.Do(func() {
		d.tailQueue = make(chan tailJob, tailQueueLen)
		go d.indexTailWorker()
	})
	select {
	case d.tailQueue <- job:
	default:
		d.tailFills.Delete(job.path) // full: the next scan of the file queues it again
	}
}

func (d *DiskWarmupCache) indexTailWorker() {
	for job := range d.tailQueue {
		d.fillIndexTail(job)
		d.tailFills.Delete(job.path)
	}
}

// tailBlocked counts a policy-cancelled tail job at the point it is dropped.
func (d *DiskWarmupCache) tailBlocked(job tailJob) bool {
	if job.gen != d.writeGeneration() {
		return true
	}
	if job.context == nil || job.context.Err() == nil {
		return false
	}
	if d.tailSkipped != nil && PolicyCancelled(job.context) {
		d.tailSkipped()
	}
	return true
}

// fillIndexTail writes one whole tail window once every piece under it has verified.
func (d *DiskWarmupCache) fillIndexTail(job tailJob) {
	defer func() {
		if r := recover(); r != nil {
			logf.Info(fmt.Sprintf("[DiskWarmup] index tail fill panicked for %s: %v", filepath.Base(job.path), r), "file", filepath.Base(job.path), "r", r)
		}
	}()
	if d.tailBlocked(job) || d.TailReady(job.hash, job.fileID) || !d.hasVerifiedSource() {
		return
	}
	tailStart, tailLen := d.tailWindow(job.path, job.fileSize)
	if !d.allocation.canFitMedia(tailLen + tailPage + allocationCoverageMax) {
		return
	}
	if RangeVerified != nil {
		if d.tailBlocked(job) {
			return
		}
		if RequestPieces != nil {
			RequestPieces(job.hash, job.fileID, tailStart, tailLen)
		}
		deadline := time.Now().Add(verifyWaitMax)
		for !RangeVerified(job.hash, job.fileID, tailStart, tailLen) {
			if d.tailBlocked(job) {
				return
			}
			if time.Now().After(deadline) {
				atomic.AddInt64(&unverifiedDrops, 1)
				logf.Info(fmt.Sprintf("[DiskWarmup] Tail of %s did not verify in %s", filepath.Base(job.path), verifyWaitMax), "file", filepath.Base(job.path), "verify_wait_max", verifyWaitMax)
				return
			}
			time.Sleep(verifyPollInterval)
		}
	}
	buf := make([]byte, tailLen)
	if d.tailBlocked(job) {
		return
	}
	if !d.copyVerified(job.hash, job.fileID, job.fileSize, tailStart, buf) || d.tailBlocked(job) {
		return
	}
	if !d.writeTailAtGeneration(job.hash, job.fileID, buf, tailStart, job.fileSize, job.gen) {
		return
	}
	d.noteWrite(job.hash, job.fileID)
	if d.TailReady(job.hash, job.fileID) {
		logf.Info(fmt.Sprintf("[DiskWarmup] TAIL COMPLETE %s (index, %.1fMB)", filepath.Base(job.path), float64(tailLen)/(1<<20)), "file", filepath.Base(job.path))
	}
}

// DropRange stops the cache serving [off, end) of file fileID, a piece range that failed its
// hash, and reports the head bytes it cut and whether it dropped the tail (Dezoxy fork). size
// is the media file's size, which places the tail window.
//
// It is for legacy mode only (no RangeVerified): there nothing verified the bytes before they
// were written. In index mode the cache holds only verified bytes, and a failed refetch must
// not take the one good copy, so the daemon never calls it.
//
//   - Head: dense from 0, so a range inside it cuts the file at off and everything after goes
//     with it. The cut runs under tailMu, as every head write does, and the size, the quota
//     ledger and the head index follow it; from its return no read reports or serves a byte
//     at or past off. A write already queued for the worker lands after it and is the second
//     drop's to take: the daemon repeats the drop after the fetch bound.
//   - Tail: sparse, with coverage per span; the tail file goes whole when the range touches
//     its window, with its coverage and its cover file, rather than keep spans whose bytes
//     were written beside the failed ones.
//
// Nil-safe.
func (d *DiskWarmupCache) DropRange(hash string, fileID int, off, end, size int64) (headCut int64, tailDropped bool) {
	if d == nil || end <= off || off < 0 {
		return 0, false
	}
	// The hash names the files this truncates and removes: never one with a path element
	// (filePath and tailPath map such a hash elsewhere; this refuses it outright).
	if strings.Contains(hash, "..") {
		return 0, false
	}
	if strings.ContainsAny(hash, `/\`) {
		return 0, false
	}
	// The paths join the configured directory, so they are clean unless that directory is
	// relative and climbs out of the working directory: refuse to cut or remove there.
	hpath, tpath := d.filePath(hash, fileID), d.tailPath(hash, fileID)
	if strings.Contains(hpath, "..") || strings.Contains(tpath, "..") {
		logf.Warn(fmt.Sprintf("[DiskWarmup] WARNING: not dropping %s file %d: cache path %q climbs out of its directory", hash, fileID, hpath), "hash", hash, "file", fileID)
		return 0, false
	}
	d.tailMu.Lock()
	defer d.tailMu.Unlock()

	if d.headSize(hpath) > off {
		headCut = d.cutHeadLocked(hpath, off)
	}
	if size > 0 && off < size {
		if start, _ := d.tailWindow(tpath, size); end > start {
			tailDropped = d.dropTailLocked(tpath)
		}
	}
	return headCut, tailDropped
}

// cutHeadLocked cuts the head file at off (0 removes it) and returns the bytes it cut. tailMu
// held.
func (d *DiskWarmupCache) cutHeadLocked(path string, off int64) int64 {
	had := d.headSize(path)
	if off <= 0 {
		d.closeHandle(path)
		d.sizeCache.Delete(path)
		if d.removed(path) {
			d.debit(path)
			d.dropChecks(path)
		}
		d.missing.Store(path, time.Now())
		return had
	}
	if err := d.truncateCacheFile(path, off); err != nil {
		logf.Info(fmt.Sprintf("[DiskWarmup] cut of %s at %d failed: %v", filepath.Base(path), off, err), "file", filepath.Base(path), "off", off, "err", err)
		return 0
	}
	// Retain the completed checks for the surviving prefix. A partial
	// block cannot be continued across a truncation of the same inode.
	delete(d.fragments, path)
	alloc := off
	if fi, err := d.statCacheFile(path); err == nil {
		alloc = max(allocatedBytes(fi), off) // a dense head holds at least its length
	}
	d.credit(path, alloc)
	d.sizeCache.Store(path, sizeEntry{size: off, updatedAt: time.Now()})
	return had - off
}

// dropTailLocked removes a tail file with its coverage and cover file, and reports whether
// there was one. tailMu held.
func (d *DiskWarmupCache) dropTailLocked(path string) bool {
	_, tracked := d.tailCoverage.Load(path)
	_, statErr := d.statCacheFile(path)
	if !tracked && statErr != nil {
		return false
	}
	d.closeHandle(path)
	d.sizeCache.Delete(path)
	d.tailCoverage.Delete(path)
	if d.removed(path) {
		d.debit(path)
		d.dropChecks(path)
	}
	d.removeFile(path + coverSuffix)
	return true
}
