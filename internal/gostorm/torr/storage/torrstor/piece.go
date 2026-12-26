package torrstor

import (
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"flodni/internal/gostorm/log"
	"flodni/internal/gostorm/settings"
)

// strictEscalationCapSeconds bounds the 30s-per-cycle escalation (see strictCycleCount) at its
// slowest tier: 30 minutes, reached only after sustained/repeated corruption (cycle 60+), not on
// an isolated event.
const strictEscalationCapSeconds = 1800

var (
	// V303: Atomic Shield Protection
	// Using atomic.Int64 to store last corruption Unix timestamp for thread-safety.
	lastCorruptionUnix atomic.Int64
	// shieldActive tracks if we are currently forcing STRICT mode due to corruption.
	shieldActive atomic.Bool
	// isWatchdogRunning prevents multiple goroutine spawns.
	isWatchdogRunning atomic.Bool
	// staticCorruptionCount tracks consecutive corrupted pieces for delayed activation.
	staticCorruptionCount atomic.Int32
	// strictCycleCount escalates the clean streak required each time STRICT is re-triggered.
	// 1st cycle: 30s, 2nd: 60s, 3rd: 90s, ... capped at strictEscalationCapSeconds. Deliberately
	// NOT reset on media.stop (Plex-internal seeks/pauses must not erase escalation history on a
	// genuinely corrupted swarm - see ResetShield). It IS reset once a full clean streak is
	// achieved (below) - without that, this global, never-otherwise-reset counter would keep
	// climbing for the process's entire uptime and every future single corruption event
	// anywhere would immediately serve the escalation cap instead of a fresh 30s.
	strictCycleCount atomic.Int32
)

// IsResponsive returns the effective state of ResponsiveMode,
// taking into account both user settings and active corruption shield.
func IsResponsive() bool {
	// If user manually disabled ResponsiveMode, it stays OFF regardless of shield.
	// If user enabled it, we return true ONLY if shield is NOT active.
	return settings.GetResponsiveMode() && !shieldActive.Load()
}

// ResetShield deactivates the Adaptive Shield on media.stop.
// strictCycleCount is intentionally preserved so that Plex-internal stop/play
// events (seeks, buffer probes) do not reset the escalation history. The cycle
// resets naturally only when a full clean streak is achieved.
func ResetShield() {
	shieldActive.Store(false)
	isWatchdogRunning.Store(false)
	staticCorruptionCount.Store(0)
}

// pieceFailHook is told, once per piece, that a piece holding data failed its hash
// (Dezoxy fork). Responsive reads hand out bytes before their piece is hashed, so copies of
// them live in the daemon's caches; the hook is how the daemon learns which range to drop.
var pieceFailHook atomic.Pointer[func(hash metainfo.Hash, off, n int64)]

// SetPieceFailHook sets the function MarkNotComplete calls when a piece that held data
// failed its hash, with the torrent's hash and the piece's byte range in the torrent
// (off, n). nil clears it. The function runs on its own goroutine: the engine calls
// MarkNotComplete with its client lock held.
func SetPieceFailHook(f func(hash metainfo.Hash, off, n int64)) {
	if f == nil {
		pieceFailHook.Store(nil)
		return
	}
	pieceFailHook.Store(&f)
}

// notifyHashFailed tells the hook which bytes of the torrent the piece covers. The last
// piece is shorter than the others: its range stops at the torrent's end.
func (p *Piece) notifyHashFailed() {
	hook := pieceFailHook.Load()
	if hook == nil {
		return
	}
	c := p.cache
	off := int64(p.Id) * c.pieceLength
	n := c.pieceLength
	if c.totalLength > 0 && off+n > c.totalLength {
		n = c.totalLength - off
	}
	if n <= 0 {
		return
	}
	fn, hash := *hook, c.hash
	safeGo(func() { fn(hash, off, n) })
}

// PieceFailureStats counts storage events since startup. Repeats include
// AfterCompletion, the first failure after a previous failure recovered.
type PieceFailureStats struct {
	Failures, Repeats, AfterCompletion, Completions int64
}

var pieceFailures struct {
	failures, repeats, afterCompletion, completions atomic.Int64
}

// PieceFailureCounts reads process totals without taking a cache lock.
func PieceFailureCounts() PieceFailureStats {
	return PieceFailureStats{
		Failures:        pieceFailures.failures.Load(),
		Repeats:         pieceFailures.repeats.Load(),
		AfterCompletion: pieceFailures.afterCompletion.Load(),
		Completions:     pieceFailures.completions.Load(),
	}
}

const (
	pieceFailed uint32 = iota + 1
	pieceRecovered
)

type Piece struct {
	storage.PieceImpl `json:"-"`

	Id   int   `json:"-"`
	Size int64 `json:"size"`

	Complete atomic.Bool `json:"-"`
	Accessed int64       `json:"accessed"`

	// completedAt is the Unix time MarkComplete last ran for this piece (Dezoxy fork),
	// 0 if never. Storage is RAM only and MarkComplete runs once the hash passed, so a
	// stamp is proof the swarm delivered the piece then. Release and MarkNotComplete
	// leave it: the delivery happened even if the bytes are gone.
	completedAt atomic.Int64 `json:"-"`

	// everComplete is set when MarkComplete first runs and never cleared (not by eviction): a
	// write into a piece that has it set, while it is not complete, is a refetch. Per cache, so
	// it is gone when the torrent closes. Feeds RefetchedBytes.
	everComplete atomic.Bool `json:"-"`

	// Zero until the first failure in this cache. The asynchronous drop
	// hook can run out of order, so record transitions here, before it.
	failureState atomic.Uint32

	// refetchedAt is the Unix time MarkComplete last ran for a piece that had completed before
	// (Dezoxy fork), 0 if it never did: the moment an evicted piece came a second time.
	refetchedAt atomic.Int64 `json:"-"`

	// Full backing capacity even for a short or partly written piece. Mirrored
	// at assignment and release so a scrape never acquires the piece lock.
	bufferCap atomic.Int64
	mPiece    *MemPiece `json:"-"`

	cache *Cache `json:"-"`
}

func NewPiece(id int, cache *Cache) *Piece {
	p := &Piece{
		Id:    id,
		cache: cache,
	}

	// V256: RAM is always the primary torrent cache.
	// UseDisk now controls our FUSE-layer disk warmup cache, not native GoStorm piece storage.
	p.mPiece = NewMemPiece(p)
	return p
}

func (p *Piece) WriteAt(b []byte, off int64) (n int, err error) {
	return p.mPiece.WriteAt(b, off)
}

func (p *Piece) ReadAt(b []byte, off int64) (n int, err error) {
	return p.mPiece.ReadAt(b, off)
}

func (p *Piece) MarkComplete() error {
	// Flodni fix: evict before the engine records this piece. A capped cache that briefly holds
	// every piece makes the engine announce "have all" and a seeding peer drops the connection as
	// mutually complete; with that seeder as the only peer the reader then waits for the next
	// tracker announce, a minute away. Eviction runs before Complete is set so the piece that is
	// completing is not a candidate: an incomplete piece is never evictable.
	runRecovered("evictNow", p.cache.evictNow)
	now := time.Now().Unix()
	p.completedAt.Store(now)
	if p.everComplete.Swap(true) {
		p.refetchedAt.Store(now)
	}
	p.mPiece.mu.Lock()
	p.mPiece.verifiedWrites = p.mPiece.writes
	p.Complete.Store(true)
	if p.mPiece.buffer != nil && p.failureState.Load() == pieceFailed {
		p.failureState.Store(pieceRecovered)
		pieceFailures.completions.Add(1)
	}
	p.mPiece.mu.Unlock()
	p.cache.dropPriority(p.Id)
	return nil
}

func (p *Piece) MarkNotComplete() error {
	p.Complete.Store(false)

	// V-evict-guard: buffer nil = pezzo evicted dalla cache, non corruzione da peer.
	// Evita falsi positivi AdaptiveShield durante eviction sotto pressione RAM.
	p.mPiece.mu.RLock()
	hasData := p.mPiece.buffer != nil
	if hasData {
		// Concurrent failures share the read lock. A completion takes the
		// write lock and counts only once, even after several failures.
		prev := p.failureState.Swap(pieceFailed)
		pieceFailures.failures.Add(1)
		if prev != 0 {
			pieceFailures.repeats.Add(1)
		}
		if prev == pieceRecovered {
			pieceFailures.afterCompletion.Add(1)
		}
	}
	p.mPiece.mu.RUnlock()
	if !hasData {
		return nil
	}

	// Past the guard only: the storage wrapper's read of an evicted piece reaches this method
	// with no buffer and must drop nothing.
	p.notifyHashFailed()

	// V303: Adaptive Responsive Shield
	// Corruption detected: update last seen Unix timestamp
	now := time.Now().Unix()
	lastCorruptionUnix.Store(now)

	// V305: Delayed STRICT Activation to prevent micro-stutters.
	// First corruption event bans the peer (engine level) but keeps FAST mode.
	// Consecutive or rapid corruption forces STRICT mode.
	if settings.GetAdaptiveShield() && settings.GetResponsiveMode() && !shieldActive.Load() {
		count := staticCorruptionCount.Add(1)
		if count > 1 {
			cycle := strictCycleCount.Add(1)
			cleanNeeded := int64(30) * int64(cycle)
			if cleanNeeded > strictEscalationCapSeconds {
				cleanNeeded = strictEscalationCapSeconds
			}
			log.TLogln("[AdaptiveShield] Persistent corruption - Force STRICT mode (Shield: ACTIVE, cycle", cycle, ", need", cleanNeeded, "s clean)")
			shieldActive.Store(true)
		} else {
			log.TLogln("[AdaptiveShield] Single corruption detected for piece", p.Id, "- FAST mode preserved, monitoring...")
		}
	}

	// Start watchdog on first corruption to clear pending state if no follow-up arrives.
	// Previously gated on shieldActive, which left staticCorruptionCount=1 dangling indefinitely.
	if staticCorruptionCount.Load() >= 1 && !isWatchdogRunning.Swap(true) {
		go func() {
			for {
				time.Sleep(1 * time.Second)
				last := lastCorruptionUnix.Load()
				elapsed := time.Since(time.Unix(last, 0))

				cycle := strictCycleCount.Load()
				cleanNeeded := time.Duration(30*cycle) * time.Second
				if cleanNeeded < 30*time.Second {
					cleanNeeded = 30 * time.Second
				}
				if cleanNeeded > strictEscalationCapSeconds*time.Second {
					cleanNeeded = strictEscalationCapSeconds * time.Second
				}

				if elapsed > cleanNeeded {
					if shieldActive.Swap(false) {
						log.TLogln("[AdaptiveShield] Clean streak detected (", cleanNeeded.Seconds(), "s) - Restoring FAST mode (Shield: OFF)")
					}
					staticCorruptionCount.Store(0)
					// Escalation history clears on a genuine clean streak (see strictCycleCount's
					// doc comment) - only media.stop/seek must NOT reset it. Without this, cycle
					// only ever grows for the process's lifetime and every future isolated
					// corruption event would immediately hit strictEscalationCapSeconds instead of
					// starting fresh at 30s.
					strictCycleCount.Store(0)
					isWatchdogRunning.Store(false)
					return
				}
			}
		}()
	}

	return nil
}

func (p *Piece) Completion() storage.Completion {
	return storage.Completion{
		Complete: p.Complete.Load(),
		Ok:       true,
	}
}

func (p *Piece) Release() {
	p.mPiece.Release()
	p.notifyReleased()
}

// notifyReleased runs after unlocking the piece: Close drops its buffer
// under the reader write lock, and the engine takes its own locks.
func (p *Piece) notifyReleased() {
	p.cache.muReaders.RLock()
	closed := p.cache.isClosed.Load()
	torr := p.cache.torrent
	p.cache.muReaders.RUnlock()
	if !closed && torr != nil {
		torr.Piece(p.Id).SetPriority(torrent.PiecePriorityNone)
		torr.Piece(p.Id).UpdateCompletion()
	}
}
