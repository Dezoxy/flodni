package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/state"
	apiUtils "flodni/internal/gostorm/web/api/utils"
	"log"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
)

// TorrentStats is used by NativeClient methods to report torrent status.
type TorrentStats struct {
	Hash          string  `json:"hash"`
	Title         string  `json:"title"`
	DownloadSpeed float64 `json:"download_speed"`
	TotalPeers    int     `json:"total_peers"`
	ActivePeers   int     `json:"active_peers"`
	Downloaded    int64   `json:"downloaded"`
}

// NativeClient abstracts direct calls to the internal GoStorm instance
// eliminating HTTP overhead for metadata operations.
type NativeClient struct {
	// Stateless client
	activeHashes  sync.Map      // Map[string]bool - Fast lookup for active torrents
	wakeSemaphore chan struct{} // V239: Limit concurrent Wake calls (max 25)
}

// NewNativeClient creates a new native bridge client
func NewNativeClient() *NativeClient {
	return &NativeClient{
		wakeSemaphore: make(chan struct{}, 25), // Max 25 concurrent Wake operations
	}
}

// OutcomeKind says what a ReachabilityOutcome reports.
type OutcomeKind uint8

const (
	// OutcomeSwarmRead: the swarm served a read.
	OutcomeSwarmRead OutcomeKind = iota
	// OutcomeMetainfo: the metainfo had to be waited for and arrived from the swarm.
	// Peers exist, but nothing was read.
	OutcomeMetainfo
	// OutcomeFailed: a session ended with a read that gave up and nothing served.
	OutcomeFailed
	// OutcomeNotStored: the engine refused to wake the torrent because it keeps no
	// record of it. Not a failed read and not a dead swarm: Source is set, Reason is not.
	OutcomeNotStored
	// OutcomeMetainfoTimeout: the metainfo did not arrive within the wake's wait. The
	// swarm could not even deliver it. Source and Reason are not set; the recorder
	// owns both and counts one per torrent per occasion, not one per attempt.
	OutcomeMetainfoTimeout
)

// Outcome is one reachability observation. Reason and Source are set for
// OutcomeFailed only; Source is also set for OutcomeNotStored.
type Outcome struct {
	Hash   string
	Kind   OutcomeKind
	Reason string
	Source string
}

// ReachabilityOutcome reports whether a release answered. Injected by main so this
// package stays unaware of the state DB; nil when no DB is wired.
//
// Two reporters, and both watch something a single read cannot show:
//
//   - Wake reports the metainfo kind when the metainfo had to be waited for and
//     arrived, which is the one thing that proves peers are there right now. When
//     it never arrives the Open fails with EIO before any session exists, so Wake
//     reports a metainfo timeout instead. It reports every attempt; the recorder
//     counts one per torrent per occasion.
//   - The session layer reports a swarm read on bytes served straight from the
//     swarm, and a failure for a whole playback session that ends with a read that
//     gave up and nothing served.
//
// What neither does is judge one read: the 8s fetch timeout bounds a FUSE read under
// the smbd D-state watchdog, and a swarm's health was never a question it could
// answer.
var ReachabilityOutcome func(Outcome)

// ActivePeers counts connections that exist for a hash, 0 when the torrent is not
// hydrated. Deliberately not TotalPeers or PendingPeers: both count t.peers, which
// AddTorrent refills from the PeerAddrs cached in the DB, so a release nobody is
// sharing any more would carry phantom peers for good.
func ActivePeers(hash string) int {
	live := torr.PeekLiveTorrent(hash).UnderlyingTorrent()
	if live == nil {
		return 0
	}
	return live.Stats().ActivePeers
}

// ErrNotStored means the engine keeps no record of the hash, so the wake refused it.
// It is the engine's own error, so a match on either name holds.
var ErrNotStored = torr.ErrNotStored

// Stored-only errors are safe to report without input or backend details.
var (
	ErrStoreUnavailable = torr.ErrStoreUnavailable
	ErrInvalidRecord    = torr.ErrInvalidRecord
	ErrInvalidWake      = torr.ErrInvalidWake
)

// ErrEngineNotReady means the wake came before the engine was up. It is transient and
// says nothing about the hash; it is never an ErrNotStored.
var ErrEngineNotReady = torr.ErrEngineNotReady

var reHexHash = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// storedMagnet is the link WakeStored hands to Wake: the bare hash. Wake takes the
// hash from a link and nothing else, so no tracker, peer or name travels with it.
func storedMagnet(hash string) string { return "magnet:?xt=urn:btih:" + hash }

// WakeStored wakes a torrent the engine closed, for a caller that has no link of its own
// (Dezoxy fork, warm on add). Wake itself refuses a hash the engine does not store,
// so this only validates the hash and delegates.
func (c *NativeClient) WakeStored(ctx context.Context, hash string) error {
	return c.wakeStored(ctx, hash, ReachabilityOutcome)
}

// WakeStoredForProbe uses the same stored-only wake as warm on add. A probe
// records one result after the data read. Metadata alone must neither clear a
// failure streak nor start one when this request times out.
func (c *NativeClient) WakeStoredForProbe(ctx context.Context, hash string) error {
	return c.wakeStored(ctx, hash, nil)
}

// WakeStoredForSubtitlePass activates only the stored torrent. A maintenance
// wake is not playback or swarm reachability evidence. Its created signal
// identifies the new engine generation even when the wake returns an error.
func (c *NativeClient) WakeStoredForSubtitlePass(ctx context.Context, hash string) (<-chan struct{}, error) {
	var created <-chan struct{}
	err := c.wakeStoredUsing(ctx, hash, nil, func(ctx context.Context, hash string) (*torr.Torrent, error) {
		t, generation, err := torr.LoadStoredForSubtitlePass(ctx, hash)
		created = generation
		return t, err
	})
	if err == nil {
		err = ctx.Err()
	}
	return created, err
}

func (c *NativeClient) wakeStored(ctx context.Context, hash string, report func(Outcome)) error {
	return c.wakeStoredUsing(ctx, hash, report, torr.LoadStoredContext)
}

func (c *NativeClient) wakeStoredUsing(ctx context.Context, hash string, report func(Outcome), load func(context.Context, string) (*torr.Torrent, error)) error {
	if !reHexHash.MatchString(hash) {
		return ErrInvalidWake
	}
	return c.wakeUsing(ctx, storedMagnet(strings.ToLower(hash)), report, load)
}

// Wake triggers the start of a torrent (Ghost -> Active) entirely in-memory
// Synchronous & Deduplicated. The link is used for its hash only: the torrent comes
// from its stored record (torr.LoadStoredContext), so a magnet's trackers and peers
// never reach a torrent. A hash with no stored metainfo is refused (hard rule 3:
// a private torrent gets no public tracker or DHT).
// Cancellation releases a wake queued for lifecycle admission or metadata.
// It cannot interrupt an engine add or save already in progress.
func (c *NativeClient) Wake(ctx context.Context, magnetUrl string, fileIdx int) error {
	return c.wake(ctx, magnetUrl, ReachabilityOutcome)
}

func (c *NativeClient) wake(ctx context.Context, magnetUrl string, report func(Outcome)) error {
	return c.wakeUsing(ctx, magnetUrl, report, torr.LoadStoredContext)
}

func (c *NativeClient) wakeUsing(ctx context.Context, magnetUrl string, report func(Outcome), load func(context.Context, string) (*torr.Torrent, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// V239-Semaphore: Guard against "Thread Exhaustion" during massive scans
	select {
	case c.wakeSemaphore <- struct{}{}:
		defer func() { <-c.wakeSemaphore }()
	default:
		// Fail-Fast: If >25 Opens are pending, we drop the request to save the filesystem.
		// Player will retry, or fail this specific file, but FUSE remains alive.
		return fmt.Errorf("wake semaphore exhausted (system busy)")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A wake takes a magnet and nothing else: any other link (an http(s) URL) would be
	// fetched by ParseLink, and a wake must never fetch or add from a link.
	if !strings.HasPrefix(magnetUrl, "magnet:") {
		return ErrInvalidWake
	}
	// 1. Parse the magnet to get its hash
	spec, err := apiUtils.ParseLink(magnetUrl)
	if err != nil {
		return ErrInvalidWake
	}
	hash := spec.InfoHash.HexString()

	// 2. Dedup: Check if already active (optimization)
	var t *torr.Torrent
	if _, ok := c.activeHashes.Load(hash); ok {
		// V255: Use PeekLiveTorrent to check RAM only, not re-activate from DB.
		if existing := torr.PeekLiveTorrent(hash); existing.UnderlyingTorrent() != nil {
			t = existing
			// A reused torrent may already be past its expiry: the ticker would close it
			// between this wake and the first read.
			t.AddExpiredTime(wakeExpiry())
			// V265: If we have an existing torrent, we fall through to the metadata check
			// instead of returning nil, to ensure Open waits if metadata isn't ready.
		} else {
			// If not in core but in our map, remove it and proceed to add
			c.activeHashes.Delete(hash)
		}
	}

	// 3. Synchronous Wakeup
	if t == nil {
		// Start the torrent from its stored record, never from the link.
		var err error
		t, err = load(ctx, hash)
		if err != nil {
			if errors.Is(err, ErrNotStored) || errors.Is(err, ErrEngineNotReady) ||
				errors.Is(err, ErrStoreUnavailable) || errors.Is(err, ErrInvalidRecord) || errors.Is(err, ErrInvalidWake) {
				return err
			}
			return fmt.Errorf("add torrent error: %w", err)
		}
	}

	// Wait for metadata
	if t != nil {
		// One synchronised snapshot: the wrapper nils its torrent on drop, so reading the
		// field repeatedly around a wait of up to 45s races with Close().
		tor := t.UnderlyingTorrent()
		if tor != nil && !torr.InfoReady(tor) {
			// Metadata NOT ready yet - wait with 45s timeout (Resilience)
			timer := time.NewTimer(45 * time.Second)
			defer timer.Stop()

			select {
			case <-tor.GotInfo():
				// Reported only here, where the metainfo demonstrably came from the swarm.
				// Below it may just as well have been injected from the DB, which says
				// nothing about whether anybody is still sharing the release.
				if report != nil {
					report(Outcome{Hash: hash, Kind: OutcomeMetainfo})
				}
			case <-tor.Closed():
				// Dropped while waiting: metadata will never arrive, so stop early
				// instead of holding the semaphore token for the full 45s.
				return fmt.Errorf("torrent closed while waiting for metadata: %s", hash)
			case <-timer.C:
				// The Open fails with EIO before the FUSE layer registers a session (it
				// registers one only after a successful wake), so no session exists to
				// condemn. Every attempt is reported; the recorder counts occasions, not
				// attempts, because a player retries.
				if report != nil {
					report(Outcome{Hash: hash, Kind: OutcomeMetainfoTimeout})
				}
				log.Printf("[NativeBridge] Metadata timeout for %s", hash)
				return fmt.Errorf("torrent metadata timeout (45s): %s", hash)
			case <-ctx.Done():
				// The caller is gone: stop waiting now so its semaphore token is
				// released, rather than after the timeout.
				return ctx.Err()
			}
		}
		pieceLenKB := 0
		if tor != nil {
			if info := tor.Info(); info != nil {
				pieceLenKB = int(info.PieceLength) / 1024
			}
		}
		// GotInfo is what every other entry point goes through: it attaches the cache
		// (without one, expiry ignores active readers), marks the torrent working and
		// renews its expiry. Info is already here, so it returns at once.
		if !t.GotInfo() {
			return fmt.Errorf("torrent closed while waking: %s", hash)
		}
		log.Printf("[NativeBridge] Metadata ready for %s (piece=%dKB)", hash, pieceLenKB)
		// V255: Save metadata to DB (only while it is missing) so next Wake() skips GotInfo() wait.
		// Note: ForceSaveTorrentToDB at torrent expiry captures the full peer swarm
		// safely (no streaming active). The previous 90s delayed goroutine was
		// removed (V306) because it fired during active playback, causing cl._mu
		// contention (PeerConns snapshot) that briefly stalled the pump.
		torr.SaveMetadataIfMissing(t)

		// Optimistic active update
		c.activeHashes.Store(hash, true)
	}

	return nil
}

// wakeExpiry is how long a woken torrent survives before its first read: the same
// idle timeout a torrent gets once it has info.
func wakeExpiry() time.Duration {
	return time.Second * time.Duration(settings.BTsets.TorrentDisconnectTimeout)
}

// CleanupHashes removes hashes from the local map that are no longer present in the GoStorm core.
// Prevents memory leaks in long-running sessions.
func (c *NativeClient) CleanupHashes() int {
	removed := 0
	c.activeHashes.Range(func(key, value interface{}) bool {
		hash := key.(string)
		// V255: Use PeekLiveTorrent to avoid re-activating expired torrents from DB.
		// GetTorrent() would re-activate DB-only entries, causing infinite loops.
		// Check Torrent handle (nil = not found, non-nil = active in engine).
		t := torr.PeekLiveTorrent(hash)
		if t.UnderlyingTorrent() == nil {
			c.activeHashes.Delete(hash)
			removed++
		}
		return true
	})
	return removed
}

// NewStreamReader creates a new stateful hybrid reader for a torrent file.
func (c *NativeClient) NewStreamReader(hash string, fileID int, totalSize int64) *NativeReader {
	return &NativeReader{
		hash:         hash,
		fileID:       fileID,
		lastActivity: time.Now(),
	}
}

// NativeReader implements a hybrid stateful/stateless reader for Torrent files.
type NativeReader struct {
	mu               sync.Mutex
	hash             string
	fileID           int
	offset           int64
	pipeReader       *io.PipeReader
	pipeWriter       *io.PipeWriter
	cancelFunc       context.CancelFunc
	closed           atomic.Bool
	lastActivity     time.Time
	interrupted      atomic.Bool // set by Interrupt and consumed by readAtOnce
	pipeReaderAtomic atomic.Pointer[io.PipeReader]
	pipeWriterAtomic atomic.Pointer[io.PipeWriter] // Close loads it without mu
	pieceLen         atomic.Int64

	// invMu guards the range of the ReadAt in flight and the invalidated flag, apart from mu:
	// a blocked read holds mu for as long as the stream stalls, and Invalidate must not wait.
	invMu       sync.Mutex
	reading     bool
	readLo      int64 // start of the bytes the read in flight can hand out
	readHi      int64 // end (exclusive), with the stream's read-ahead slack
	invalidated bool  // set by Invalidate on an overlap, cleared when ReadAt reports it
	// lastEnd is where the last ReadAt ended (hasRead says there was one): the stream's copy
	// buffer holds bytes from there on. stale marks the stream as holding bytes of a failed
	// piece; the next ReadAt opens a fresh connection first.
	lastEnd int64
	hasRead bool
	stale   bool
}

func (r *NativeReader) SetPieceLen(n int64) { r.pieceLen.Store(n) }

// streamAheadSlack is how far past a read the stream may already have pulled bytes through
// its copy buffer (the HTTP range copy reads in 32 KiB steps; this leaves a wide margin): the
// bytes of a failed piece just beyond the read would come with the next one.
const streamAheadSlack = 1 << 20

// Invalidate ends the ReadAt in flight if it concerns [off, end) of file fileID of torrent
// hash (Dezoxy fork): the bytes it has gathered or may hand out next come from a piece that
// failed its hash. The read returns (0, ErrInterrupted), whatever it had gathered, so the
// caller caches nothing of it and retries. A plain Interrupt (a seek) is unchanged: it still
// returns the bytes gathered. It reports whether a read was ended.
//
// With no read in flight the stream may still hold bytes it pulled ahead of the reader (its
// copy buffer, up to streamAheadSlack past where the last read ended). A failed range there
// marks the stream stale instead: the next ReadAt drops the connection and reads from a fresh
// one, as an ordinary read (no error). A range elsewhere, or of another file, does nothing.
func (r *NativeReader) Invalidate(hash string, fileID int, off, end int64) bool {
	if r == nil || end <= off || fileID != r.fileID || !strings.EqualFold(hash, r.hash) {
		return false
	}
	r.invMu.Lock()
	defer r.invMu.Unlock()
	if !r.reading {
		if r.hasRead && off < r.lastEnd+streamAheadSlack && end > r.lastEnd {
			r.stale = true
		}
		return false
	}
	if off >= r.readHi || end <= r.readLo {
		return false
	}
	r.invalidated = true
	// Under invMu: the read reports the invalidation only after this, so the flag Interrupt
	// sets is always the one it clears. Interrupt takes no lock of its own.
	r.Interrupt()
	return true
}

// ErrInterrupted is returned by ReadAt when the pipe was closed by Interrupt().
var ErrInterrupted = fmt.Errorf("interrupted by seek")

// Short reads reported as success. io.ReadFull returns ErrUnexpectedEOF when the stream ends
// early — a stalled pipe closed by FetchBlock's 8s timeout, or a hiccup mid-stream — and every
// site below maps that to (n, nil). The caller cannot tell a partial read from a complete one,
// and with FUSE on the kernel page cache (no direct_io) a short read makes the kernel zero-fill
// the rest of the page and mark it uptodate: that region then serves zeros for good.
var shortReadStream atomic.Int64 // ReadAt: sequential, smart-seek and hard-seek paths
var shortReadFetch atomic.Int64  // FetchBlock: the stateless path behind the FUSE fallback

// ShortReadCounts returns the number of short reads reported as success, by path.
func ShortReadCounts() (stream, fetch int64) {
	return shortReadStream.Load(), shortReadFetch.Load()
}

// Outcome of ReadAt's fill loop, per call that needed it: repaired = p was filled after a
// reconnect, unfilled = it stayed short and the caller sees a gap.
var shortReadRepaired atomic.Int64
var shortReadUnfilled atomic.Int64

// ShortReadRepairCounts returns the fill-loop outcomes.
func ShortReadRepairCounts() (repaired, unfilled int64) {
	return shortReadRepaired.Load(), shortReadUnfilled.Load()
}

// readAtFillAttempts bounds the reconnects behind one ReadAt. Each readAtOnce that has to
// hard-seek pays a stream restart, so this trades a bounded stall against a short chunk.
const readAtFillAttempts = 4

// ReadAt implements io.ReaderAt. It fills p completely: a partial read leaves the pump
// caching a chunk shorter than the reader asked for, and every later read spanning the
// missing tail misses the read-ahead cache and pays a blocking FetchBlock (seconds, against
// ~1ms for a cache hit). Stopping short is what turns a dead pipe into a stall downstream.
func (r *NativeReader) ReadAt(p []byte, off int64) (int, error) {
	r.invMu.Lock()
	r.reading, r.invalidated = true, false
	r.readLo, r.readHi = off, off+int64(len(p))+streamAheadSlack
	stale := r.stale
	r.stale = false
	r.invMu.Unlock()
	if stale {
		r.resetStream() // the next readAtOnce starts a fresh stream at off
	}

	n, err := r.fillAt(p, off)

	r.invMu.Lock()
	invalidated := r.invalidated
	r.reading, r.invalidated = false, false
	r.hasRead, r.lastEnd = true, off+int64(n)
	r.invMu.Unlock()
	if invalidated {
		// The interrupt Invalidate raised is answered here: leaving it set would end the next
		// read for a reason that is already dealt with. The closed pipe makes that read reconnect.
		r.interrupted.Store(false)
		return 0, ErrInterrupted
	}
	return n, err
}

// fillAt is ReadAt without the invalidation bookkeeping.
func (r *NativeReader) fillAt(p []byte, off int64) (int, error) {
	total, resets := 0, 0
	var err error
	for total < len(p) {
		var n int
		n, err = r.readAtOnce(p[total:], off+int64(total))
		total += n
		// End of file is not a failure: the pump's caller treats any error as "retry this
		// same offset", which at the last chunk would spin forever instead of finishing.
		if err == io.EOF && total > 0 {
			err = nil
			break
		}
		if err != nil || total >= len(p) {
			break
		}
		// The stream ended before p was full. On the sequential path a dead pipe keeps
		// returning (0, nil), so it has to be dropped explicitly to force a reconnect.
		if resets >= readAtFillAttempts {
			break
		}
		if n == 0 && resets > 0 {
			break // a freshly started stream produced nothing: genuine end of file
		}
		resets++
		r.resetStream()
	}

	// A seek aborts the fill deliberately; counting it as unfilled would poison the very
	// metric used to judge whether the reconnect works.
	if resets > 0 && err != ErrInterrupted {
		if total == len(p) {
			shortReadRepaired.Add(1)
		} else {
			shortReadUnfilled.Add(1)
		}
	}
	return total, err
}

// resetStream drops the current pipe so the next readAtOnce takes the hard-seek path.
func (r *NativeReader) resetStream() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pipeReader != nil {
		r.closeStream()
	}
}

func (r *NativeReader) readAtOnce(p []byte, off int64) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	r.lastActivity = time.Now()

	// V286: Check for interrupt BEFORE any operation
	if r.interrupted.Swap(false) {
		r.closeStream()
		return 0, ErrInterrupted
	}

	// 1. Sequential Match
	if r.pipeReader != nil && off == r.offset {
		n, err = io.ReadFull(r.pipeReader, p)
		r.offset += int64(n)

		// V286-fix: check interrupted BEFORE EOF — Close() closes pipeWriter without
		// lock (deadlock fix), so it can cause io.EOF/ErrUnexpectedEOF that would
		// otherwise mask an in-progress seek and silently corrupt the read offset.
		if r.interrupted.Swap(false) {
			r.closeStream()
			return 0, ErrInterrupted
		}

		if err == nil || err == io.EOF || err == io.ErrUnexpectedEOF {
			if err != nil && n < len(p) {
				shortReadStream.Add(1)
			}
			return n, nil
		}

		// V257: Resilience Fix - If pipe fails, attempt one transparent reconnect
		log.Printf("[NativeReader] Sequential Read Error: %v - Attempting Transparent Reconnect at offset %d", err, off)
	}

	// 2. Smart Seek
	if r.pipeReader != nil && off > r.offset && off-r.offset < 2*1024*1024 {
		skip := off - r.offset
		_, errSkip := io.CopyN(io.Discard, r.pipeReader, skip)
		if errSkip == nil {
			r.offset = off
			n, err = io.ReadFull(r.pipeReader, p)
			r.offset += int64(n)
			if err == nil || err == io.EOF || err == io.ErrUnexpectedEOF {
				if err != nil && n < len(p) {
					shortReadStream.Add(1)
				}
				return n, nil
			}
			log.Printf("[NativeReader] Smart Seek Read Error: %v - Attempting Transparent Reconnect at offset %d", err, off)
		}

		if r.interrupted.Swap(false) {
			r.closeStream()
			return 0, ErrInterrupted
		}
	}

	// Avoid opening a new stream for an interrupted read.
	if r.interrupted.Swap(false) {
		if r.pipeReader != nil {
			r.closeStream()
		}
		return 0, ErrInterrupted
	}

	// 4. Hard Seek (Recovery Path for errors or large seeks)
	if r.pipeReader != nil {
		r.closeStream()
	}

	err = startStreamFn(r, off)
	// Interrupt may have found no pipe to close while the stream was opening.
	// Consume it here even if opening failed, before it can affect the next read.
	if r.interrupted.Swap(false) {
		r.closeStream()
		return 0, ErrInterrupted
	}
	// Close may also have missed the new pipe while waiting for mu.
	if r.closed.Load() {
		r.closeStream()
		return 0, io.ErrClosedPipe
	}
	if err != nil {
		return 0, err
	}

	n, err = io.ReadFull(r.pipeReader, p)
	r.offset += int64(n)
	if r.interrupted.Swap(false) {
		r.closeStream()
		// A seek keeps the prefix. ReadAt discards it on invalidation.
		return n, ErrInterrupted
	}
	if err == io.ErrUnexpectedEOF {
		if n < len(p) {
			shortReadStream.Add(1)
		}
		return n, nil
	}
	return n, err
}

// V286: Interrupt unblocks a blocked ReadAt by closing the pipe reader.
// Sets interrupted flag so ReadAt returns ErrInterrupted reliably.
func (r *NativeReader) Interrupt() {
	if r == nil {
		return // the handle was released; the pump keeps its own captured copy
	}
	r.interrupted.Store(true)
	if pr := r.pipeReaderAtomic.Load(); pr != nil {
		pr.Close() // Reader side close is enough to unblock ReadFull
	}
}

// startStreamFn opens the stream; a var so the reconnect path can be exercised without a
// live torrent, the same injection seam used for warmup.TailFetch.
var startStreamFn = (*NativeReader).startStream

func (r *NativeReader) startStream(off int64) error {
	// V255: Use PeekLiveTorrent to avoid extending expiry timer on every Hard Seek.
	t := torr.PeekLiveTorrent(r.hash)
	if t.UnderlyingTorrent() == nil {
		return fmt.Errorf("torrent not found")
	}

	pr, pw := io.Pipe()
	r.pipeReader = pr
	r.pipeReaderAtomic.Store(pr)
	r.pipeWriter = pw
	r.pipeWriterAtomic.Store(pw)
	r.offset = off

	// V460: Use a context that we can cancel explicitly on Close()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancelFunc = cancel

	// Create request with our explicit context
	req, _ := http.NewRequestWithContext(ctx, "GET", "/stream", nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))

	resp := &PipeResponseWriter{
		writer: pw,
		header: make(http.Header),
	}

	go func() {
		defer pw.Close()
		if err := t.Stream(r.fileID, req, resp); err != nil {
			log.Printf("[NativeReader] Stream error at off=%dMB fileID=%d hash=%s: %v",
				off/(1024*1024), r.fileID, r.hash[:8], err)
		}
	}()

	return nil
}

func (r *NativeReader) closeStream() {
	// V460: Cancel context FIRST to trigger GoStorm exit
	if r.cancelFunc != nil {
		r.cancelFunc()
		r.cancelFunc = nil
	}

	// Small delay to allow context propagation? No, BoltDB/RAM is fast.

	if r.pipeReader != nil {
		r.pipeReaderAtomic.Store(nil)
		r.pipeReader.Close()
		r.pipeReader = nil
	}
	if r.pipeWriter != nil {
		r.pipeWriterAtomic.Store(nil)
		r.pipeWriter.Close()
		r.pipeWriter = nil
	}
}

func (r *NativeReader) Close() error {
	// Mark the reader closed before looking up the writer. If we miss a new
	// pipe, the opener sees the mark before it can block in ReadFull with mu held.
	r.closed.Store(true)
	if pw := r.pipeWriterAtomic.Load(); pw != nil {
		pw.Close()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeStream()
	return nil
}

func (r *NativeReader) IsIdle(d time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.lastActivity) > d
}

// fetchBlockTimeout bounds a stateless fetch. 3 retries x 8s = 27s max FUSE block, under the
// 60s smbd D-state watchdog. A var so a test can wait it out in milliseconds.
var fetchBlockTimeout = 8 * time.Second

// FetchBlockTimeout is how long one FetchBlock or FetchAhead may run, the longest a fetch that
// started before a hash failure can still deliver its bytes. A function, not the variable, so
// the daemon reads the bound this package enforces.
func FetchBlockTimeout() time.Duration { return fetchBlockTimeout }

// streamRangeFn opens a byte stream for [offset, offset+length) into pw. A
// positive demandSize requires the stored file to keep that exact size.
var streamRangeFn = streamRange

// Range lookup can wait on an engine lock that does not observe context
// cancellation. Bound outstanding setups and keep buffers out of their closure.
var rangeSetupSlots = make(chan struct{}, 32)

func openStreamRange(ctx context.Context, hash string, fileID int, offset, length, demandSize int64, pw *io.PipeWriter) error {
	select {
	case rangeSetupSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan error, 1)
	openRange := streamRangeFn
	go func() {
		defer func() { <-rangeSetupSlots }()
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("range setup panic: %v", r)
			}
		}()
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- openRange(ctx, hash, fileID, offset, length, demandSize, pw)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func streamRange(ctx context.Context, hash string, fileID int, offset, length, demandSize int64, pw *io.PipeWriter) error {
	t := torr.PeekLiveTorrent(hash)
	if t.UnderlyingTorrent() == nil {
		return fmt.Errorf("torrent not found")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", "/stream", nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp := &PipeResponseWriter{writer: pw, header: make(http.Header)}
	go func() {
		defer pw.Close()
		if demandSize > 0 {
			if err := t.StreamDemand(fileID, demandSize, req, resp); err != nil {
				_ = pw.CloseWithError(err)
			}
			return
		}
		if err := t.Stream(fileID, req, resp); err != nil {
			log.Printf("[NativeReader] streamRange error hash=%s fileID=%d: %v", hash, fileID, err)
		}
	}()
	return nil
}

// The background fill reports progress in steps that start at fetchFillFirstStep and double up to
// fetchFillStep. Chunks now arrive in order from the read position, so the reads right after a
// miss (a seek) need small first steps; later steps grow to bound the caller's re-cache copies.
var (
	fetchFillFirstStep = 256 << 10
	fetchFillStep      = 4 << 20
)

// ErrLiveReadTimeout marks a deadline after the engine started serving the
// requested range and before it returned any bytes.
var ErrLiveReadTimeout = errors.New("live torrent read delivered no bytes before deadline")

func rangeContextError(parent, stream context.Context, progress *torr.StreamReadProgress) error {
	err := parent.Err()
	if err == nil {
		err = stream.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) && progress.StartedWithoutBytes() {
		return errors.Join(err, ErrLiveReadTimeout)
	}
	return err
}

// FetchAhead fills buf with [offset, offset+len(buf)) but returns as soon as the first
// len(dest) bytes are copied into dest. A blocking FUSE read needs one FUSE block, not the
// whole read-ahead window: waiting for the window multiplied every cache miss by the ratio
// between them (1MB asked, 16MB awaited) and is what made a miss a multi-second stall.
//
// buf belongs to FetchAhead until onFill reports done — the background fill keeps writing into
// it — so the caller must not recycle buf before then, and may only read buf[:n] for the n it
// was last handed. onFill(n, false, nil) fires as the window grows, so the caller can widen its
// cache entry and let the reads behind this one land while the tail is still arriving; it fires
// exactly once with done=true, including when the head itself fails.
func (c *NativeClient) FetchAhead(parent context.Context, hash string, fileID int, offset int64, buf, dest []byte, onFill func(n int, done bool, err error)) (int, error) {
	head := len(dest)
	if head > len(buf) {
		head = len(buf)
	}
	if head <= 0 {
		onFill(0, true, nil)
		return 0, fmt.Errorf("empty read")
	}

	if err := parent.Err(); err != nil {
		onFill(0, true, err)
		return 0, err
	}

	pr, pw := io.Pipe()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), fetchBlockTimeout)
	ctx, progress := torr.WithStreamReadProgress(ctx)

	// Closing the pipe releases the worker's read even if the torrent stream
	// fails to close it. The caller also selects on ctx in case setup stalls.
	stopPipeClose := context.AfterFunc(ctx, func() { _ = pr.Close() })

	type headResult struct {
		n   int
		err error
	}
	ready := make(chan headResult, 1)
	headConsumed := make(chan struct{})
	defer close(headConsumed)

	go func() {
		headSent := false
		finished := false
		finish := func(n int, err error) {
			finished = true
			onFill(n, true, err)
		}
		sendHead := func(n int, err error) {
			ready <- headResult{n, err}
			headSent = true
			// Hold the pooled buffer until the caller has copied the head or left.
			<-headConsumed
		}
		defer cancel()
		defer stopPipeClose()
		defer func() {
			_ = pr.Close()
			_ = pw.Close()
			if r := recover(); r != nil {
				err := fmt.Errorf("fill panic: %v", r)
				log.Printf("[NativeReader] FetchAhead fill panicked at off=%d: %v", offset, r)
				if !headSent {
					sendHead(0, err)
				}
				if !finished {
					finish(0, err)
				}
			}
		}()
		if err := openStreamRange(ctx, hash, fileID, offset, int64(len(buf)), 0, pw); err != nil {
			sendHead(0, err)
			finish(0, err)
			return
		}

		n, err := io.ReadFull(pr, buf[:head])
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if err == io.ErrUnexpectedEOF || (err == io.EOF && n > 0) {
			shortReadFetch.Add(1)
			err = nil
		}
		sendHead(n, err)

		if err != nil || n < head {
			pr.Close()
			finish(n, err)
			return
		}

		total := n
		step := min(fetchFillFirstStep, fetchFillStep)
		for total < len(buf) {
			end := total + step
			if end > len(buf) {
				end = len(buf)
			}
			step = min(step*2, fetchFillStep)
			m, stepErr := io.ReadFull(pr, buf[total:end])
			total += m
			if stepErr != nil {
				pr.Close()
				if stepErr == io.ErrUnexpectedEOF || stepErr == io.EOF {
					if total < len(buf) {
						shortReadFetch.Add(1)
					}
					stepErr = nil
				}
				finish(total, stepErr)
				return
			}
			if total < len(buf) {
				onFill(total, false, nil)
			}
		}
		pr.Close()
		finish(total, nil)
	}()

	var r headResult
	select {
	case <-parent.Done():
	case <-ctx.Done():
	case r = <-ready:
	}
	// The request owns only the head wait. Cancel an abandoned stream
	// directly, even if the head became ready concurrently with cancellation.
	// A successful head leaves the bounded background fill running.
	if err := rangeContextError(parent, ctx, progress); err != nil {
		cancel()
		return 0, err
	}
	if r.err == nil && r.n > 0 {
		copy(dest, buf[:r.n])
	}
	return r.n, r.err
}

// FetchBlock performs an atomic, stateless read from the Torrent Core.
func (c *NativeClient) FetchBlock(hash string, fileID int, offset int64, p []byte) (int, error) {
	return c.FetchBlockContext(context.Background(), hash, fileID, offset, p)
}

// FetchBlockContext is a stateless range fetch that also stops when the caller leaves.
func (c *NativeClient) FetchBlockContext(parent context.Context, hash string, fileID int, offset int64, p []byte) (int, error) {
	return c.fetchBlock(parent, hash, fileID, 0, offset, p)
}

// FetchDemand serves only the requested range of a cold file and requires the
// live file at fileID to still have the resolved size.
func (c *NativeClient) FetchDemand(parent context.Context, hash string, fileID int, size, offset int64, p []byte) (int, error) {
	if size <= 0 || offset < 0 || len(p) == 0 || offset > size-int64(len(p)) {
		return 0, torr.ErrProbeFile
	}
	return c.fetchBlock(parent, hash, fileID, size, offset, p)
}

func (c *NativeClient) fetchBlock(parent context.Context, hash string, fileID int, demandSize, offset int64, p []byte) (int, error) {
	if err := parent.Err(); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(parent, fetchBlockTimeout)
	ctx, progress := torr.WithStreamReadProgress(ctx)
	defer cancel()

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	if err := openStreamRange(ctx, hash, fileID, offset, int64(len(p)), demandSize, pw); err != nil {
		return 0, err
	}

	// Closing the read end releases io.ReadFull even if the stream has not
	// closed the writer.
	stopPipeClose := context.AfterFunc(ctx, func() { _ = pr.Close() })
	defer stopPipeClose()

	n, err := io.ReadFull(pr, p)
	if ctx.Err() != nil {
		return n, rangeContextError(parent, ctx, progress)
	}

	if err == io.ErrUnexpectedEOF {
		if n < len(p) {
			shortReadFetch.Add(1)
		}
		return n, nil
	}

	return n, err
}

// ListTorrents returns all torrents
func (c *NativeClient) ListTorrents() ([]TorrentStats, error) {
	list := torr.ListTorrent()
	result := make([]TorrentStats, 0, len(list))

	for _, t := range list {
		if t != nil {
			result = append(result, *convertStatusToStats(t.Status()))
		}
	}
	return result, nil
}

// PipeResponseWriter bridges GoStorm's HTTP responses to our Go pipe.
//
// Only a 2xx response puts bytes in the pipe. torr.Stream answers a refusal with error text
// (http.NotFound, a 403, the 416 http.ServeContent gives a range past the end), and that text
// must never reach a reader as file bytes. On a non-2xx status the pipe is closed with an error
// naming the status, so the reader gets that error instead of a short read; the stream
// goroutine's deferred Close keeps it, as io.Pipe keeps the first close error. As in net/http,
// the first WriteHeader wins and a Write with no WriteHeader before it is an implicit 200.
// Like any http.ResponseWriter it is used from one goroutine.
type PipeResponseWriter struct {
	writer *io.PipeWriter
	header http.Header
	status int   // 0 until the first WriteHeader or Write
	err    error // the status error, set when the first status was not 2xx
}

func (w *PipeResponseWriter) Header() http.Header { return w.header }

func (w *PipeResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.err != nil {
		return 0, w.err
	}
	return w.writer.Write(p)
}

func (w *PipeResponseWriter) WriteHeader(statusCode int) {
	if w.status != 0 {
		return
	}
	w.status = statusCode
	if statusCode < 200 || statusCode > 299 {
		w.err = fmt.Errorf("stream response status %d %s", statusCode, http.StatusText(statusCode))
		_ = w.writer.CloseWithError(w.err)
	}
}

// convertStatusToStats maps internal TorrentStatus to our local TorrentStats struct
func convertStatusToStats(st *state.TorrentStatus) *TorrentStats {
	if st == nil {
		return nil
	}

	return &TorrentStats{
		Hash:          st.Hash,
		Title:         st.Title,
		DownloadSpeed: st.DownloadSpeed,
		TotalPeers:    st.TotalPeers,
		ActivePeers:   st.ActivePeers,
		Downloaded:    st.LoadedSize,
	}
}

// FilePieceMap is the engine's view of the pieces under one file from a read position:
// Complete[k] says whether piece First+k is verified complete. PieceLen is the torrent's
// piece length and FileOffset where the file starts inside the torrent, so file offset x
// lies in piece (FileOffset+x)/PieceLen.
type FilePieceMap struct {
	PieceLen   int64
	FileOffset int64
	First      int
	Complete   []bool
}

// FilePieces snapshots the pieces covering fileID's bytes [from, limit).
// A RAM miss returns nil without a database lookup, wake or expiry refresh.
func FilePieces(hash string, fileID int, from, limit int64) *FilePieceMap {
	if from < 0 || limit <= from {
		return nil
	}
	return filePieces(torr.PeekLiveTorrent(hash), fileID, from, limit)
}

func filePieces(t *torr.Torrent, fileID int, from, limit int64) *FilePieceMap {
	live := t.UnderlyingTorrent()
	file := t.ResidentFile(live, fileID)
	// Close can clear the wrapper pointer at any time. Keep one generation
	// for the file offset, piece length and the engine's locked bitmap read.
	if file == nil || file.Offset() < 0 || file.Offset() > math.MaxInt64-(limit-1) {
		return nil
	}
	info := live.Info()
	if info == nil || info.PieceLength <= 0 {
		return nil
	}
	pl := info.PieceLength
	first := (file.Offset() + from) / pl
	last := (file.Offset() + (limit - 1)) / pl
	if last > math.MaxInt || last-first >= int64(math.MaxInt) {
		return nil
	}
	return &FilePieceMap{PieceLen: pl, FileOffset: file.Offset(), First: int(first),
		Complete: live.CompletePieces(int(first), int(last-first+1))}
}

// FilePiecesBounded is a best-effort demand observation. It skips busy
// registries and missing cached file tables, and bounds the bitmap work.
func FilePiecesBounded(hash string, fileID int, from, limit int64, maxPieces int) *FilePieceMap {
	if from < 0 || limit <= from || maxPieces <= 0 {
		return nil
	}
	file := torr.TryTelemetryFile(hash, fileID)
	if file == nil || limit > file.Length() {
		return nil
	}
	return filePiecesBounded(file, from, limit, maxPieces)
}

func filePiecesBounded(file *torrent.File, from, limit int64, maxPieces int) *FilePieceMap {
	if file == nil || file.Offset() < 0 || file.Offset() > math.MaxInt64-limit {
		return nil
	}
	off := file.Offset()
	pl, first, complete := file.Torrent().TryCompletePieces(off+from, off+limit, maxPieces)
	if complete == nil {
		return nil
	}
	return &FilePieceMap{PieceLen: pl, FileOffset: off, First: first, Complete: complete}
}
