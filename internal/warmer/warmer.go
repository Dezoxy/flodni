// Package warmer is warm on add (Dezoxy fork, Readiness step 2): when the library files a
// title, it completes the head and tail windows of the title's files in the background,
// so the first play does not wait for the swarm. It fills through warmup.FillWindows and
// records what happened per file. Everything it touches is injected (Deps), so it needs
// no engine, cache or database to be tested.
//
// The queue is in memory: a restart forgets it, and the per-file record says which files
// were never warmed. Deps.Queued also marks each file at enqueue, until an attempt
// records an outcome, so a file a restart or a wake error left is still known. Two workers take one hash at a time. Playback pauses all of it.
//
// Catch-up (Readiness step 3) is a second trigger on the same queue: AddCatchup takes
// eligible library files, and the Feeder in catchup.go hands them in
// one hash at a time, slowly, only while the warmer is idle. Catch-up checks for room
// before waking a torrent and leaves the pass if it cannot make room. By default it
// evicts nothing. If enabled, it requires current play evidence like warm on add
// and protects even files whose play has expired.
// Which files are candidates, and the passes, are the daemon's (warm_catchup.go).
package warmer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/warmup"
)

// Trigger is the label of every warm on add fill, log line and counter.
const Trigger = "add"

// TriggerCatchup labels the fills of catch-up (Readiness step 3): files of the library
// that were never warmed, handed in by AddCatchup.
const TriggerCatchup = "catchup"

// TriggerNext labels the fills of the next episode (roadmap step 23, opt-in): while an
// episode plays, AddNext fills the windows of the one after it. Such a fill never
// evicts and, unlike the others, does not pause for a playback.
const TriggerNext = "next"

// TriggerManual is a single operator-requested fill that may not evict other files.
const TriggerManual = "manual"

// Triggers lists every trigger, so the metrics can emit each at 0.
var Triggers = []string{Trigger, TriggerCatchup, TriggerNext, TriggerManual}

// ErrNotStored is what WakeStored returns for a hash the engine refuses to wake because
// it no longer stores the torrent (hard rule 3). Any other wake error means busy or
// broken; this one means the hash can never be woken from here.
var ErrNotStored = errors.New("the engine does not store this torrent")

// ErrIndexMismatch is what Deps.Fill returns when the file the stub's index names in the
// engine is not the file the stub describes (its length differs). Filling would write
// another file's bytes under this key. The file is skipped: no retry, no cache state and
// no swarm evidence, because nothing about the swarm or the cache was learned.
var ErrIndexMismatch = errors.New("the stub's file index names another file in the torrent")

// Outcomes of an attempt, the outcome label of flodni_warm_fills_total. A pause, a
// shutdown and a removal record nothing and are not outcomes.
const (
	OutcomeWarmed           = "warmed"
	OutcomePresent          = "present"
	OutcomeAlreadyWarm      = "already_warm"
	OutcomeNoRoom           = "no_room"
	OutcomeFailed           = "failed"
	OutcomeEvicted          = "evicted"
	OutcomeLost             = "lost"
	OutcomeWriteFailed      = "write_failed"
	OutcomeWakeError        = "wake_error"
	OutcomeSkipped          = "skipped"
	OutcomeIndexMismatch    = "index_mismatch"
	OutcomeDroppedQueueFull = "dropped_queue_full"
)

// Outcomes lists every outcome, so the metrics can emit each at 0.
var Outcomes = []string{OutcomeWarmed, OutcomePresent, OutcomeAlreadyWarm, OutcomeNoRoom, OutcomeFailed,
	OutcomeEvicted, OutcomeLost, OutcomeWriteFailed, OutcomeWakeError, OutcomeSkipped, OutcomeIndexMismatch, OutcomeDroppedQueueFull}

// Values of the per-file record the warmer writes.
const (
	ReadWarmed  = "warmed"
	ReadPresent = "present"
	ReadFailed  = "failed"

	CacheCached            = "cached"
	CacheEvicted           = "evicted"
	CacheLost              = "lost"
	CacheWriteFailed       = "write_failed"
	CacheDroppedQuota      = "dropped_quota"
	CacheDroppedNoEvidence = "dropped_no_evidence"
)

// CacheFailureReasons are the reason labels of flodni_warm_cache_failures_total.
var CacheFailureReasons = []string{CacheLost, CacheWriteFailed}

// Why a read gave up, as readability.go spells it. After either of these the swarm is
// not there at all, so the rest of the job would only wait out the same timeouts.
const (
	reasonNoPeers   = "no_peers"
	reasonNotActive = "not_active"
)

// File is one media file of an added title: the engine's file id and its size.
type File struct {
	Index int
	Size  int64
	Path  string // optional physical stub path for a warm-on-add follow-up
}

// Update is one observation for the per-file record. An empty Readability or Cache
// leaves that field alone; a zero time is absent.
type Update struct {
	Key         warmup.FileKey
	Readability string
	Cache       string
	DeliveredAt time.Time
	AttemptAt   time.Time
	// ClearQueued ends the file's queued mark (Deps.Queued): the attempt recorded an
	// outcome. It touches nothing else.
	ClearQueued bool
}

// Deps is everything the warmer needs from outside. Every func is required except
// those with documented defaults.
type Deps struct {
	// Enabled is read at enqueue.
	Enabled func() bool
	// WarmContext is cancelled when a release becomes cold. It stays cancelled
	// if the release later returns to normal. Nil means all releases are eligible.
	WarmContext func(hash string) context.Context
	// PolicySkipped counts files excluded from automatic warming.
	PolicySkipped func(trigger string, files int)
	// PlaybackOpen reports a playback in progress. It may cache; it is polled by every
	// worker before it takes a job and by each fill every 500 ms.
	PlaybackOpen func() bool
	// MemoryPressure defers all background fills, including next episodes.
	// Nil means no pressure. Like PlaybackOpen it must be cheap to poll.
	MemoryPressure func() bool
	// Live reports that the engine holds the torrent in RAM.
	Live func(hash string) bool
	// WakeStored wakes a closed torrent from the hash alone and must refuse a hash the
	// engine no longer stores (hard rule 3), with an error that wraps ErrNotStored.
	WakeStored func(ctx context.Context, hash string) error
	// Policy is the eviction policy in force now: never EvictAny.
	Policy func() warmup.EvictPolicy
	// CatchupEvictNeverPlayed allows catch-up to use Policy (nil: disabled).
	// Checked at preflight, fill and victim selection, including retries.
	CatchupEvictNeverPlayed func() bool
	// CatchupEverPlayed protects files whose recorded play predates the cache's
	// playback protection period. Catch-up eviction requires this check.
	CatchupEverPlayed func(warmup.FileKey) bool
	// Fill is warmup.FillWindows.
	Fill func(warmup.FillRequest) (warmup.FillResult, error)
	// DeliveredAt is the time the swarm delivered a piece under the file's windows,
	// zero when no stamp exists.
	DeliveredAt func(k warmup.FileKey, fileSize int64) time.Time
	// EvictedSince reports a confirmed quota eviction of the file at or after since.
	EvictedSince func(k warmup.FileKey, since time.Time) bool
	// Record applies an Update to the per-file record.
	Record func(Update)
	// AfterAddFill is optional work after a recorded successful warm-on-add
	// fill. It must observe stop while it works. A panic in it does not change
	// the fill outcome or stop the job's other files.
	AfterAddFill func(k warmup.FileKey, size int64, path string, stop func() bool)
	// Queued marks files as queued, before Add enqueues them (nil: no mark). The mark
	// stays until an attempt records an outcome (Update.ClearQueued), so a file lost to
	// a restart, a wake error or a full queue is still marked, and the catch-up scope
	// "retries" finds it. It may block: it runs on the caller of Add, before the
	// warmer's lock is taken, so a worker cannot clear a mark that is not written yet.
	Queued func(keys []warmup.FileKey)
	// SwarmRead stamps the per-torrent record: the swarm delivered bytes at that time.
	SwarmRead func(hash string, at time.Time)
	// Classify says why a timed-out fill got nothing: no_peers, not_active or timeout.
	Classify func(hash string) string
	// RemoveCache deletes the hash's cache files and forgets its records. Called again
	// after a fill that was cancelled by a removal.
	RemoveCache func(hash string)

	Now func() time.Time
	// Log receives one "[Warm] {json}" line per attempt.
	Log func(line string)
	// Stop ends the workers; closing it is shutdown.
	Stop <-chan struct{}

	Workers   int // 0 means 2
	MaxQueued int // 0 means 4096 files
	// RetryDelays are the waits before each retry of a cache-side failure; nil means
	// 10 minutes, 1 hour and 6 hours, then the file is left alone.
	RetryDelays []time.Duration
	ResumePoll  time.Duration // 0 means 5 s: playback must be clear on two polls this far apart
	EvictWait   time.Duration // 0 means 1 s: how long to wait for the eviction mark
}

// TriggerStats is one trigger's share of the fills.
type TriggerStats struct {
	Fills     map[string]int64 // by outcome; every outcome present
	HeadBytes int64
	TailBytes int64
}

// Stats is a snapshot for the metrics. Fills, HeadBytes and TailBytes add up every
// trigger; ByTrigger splits them, with every trigger present.
type Stats struct {
	Fills         map[string]int64 // by outcome; every outcome present
	HeadBytes     int64
	TailBytes     int64
	ByTrigger     map[string]TriggerStats
	CacheFailures map[string]int64 // by reason; every reason present
	QueueFiles    int
	Paused        bool // playback pause only

	RetriesScheduled, RetriesStarted, RetriesExhausted int64
}

type file struct {
	idx       int
	size      int64
	path      string
	trigger   string    // Trigger or TriggerCatchup; it stays with the file across requeues and retries
	delivered time.Time // latest swarm delivery seen for this file, across attempts
	retries   int

	retryPending bool // consume once when the worker starts, even if it later pauses
}

type job struct {
	hash   string
	files  []*file // still to do, in order
	all    []warmup.FileKey
	epoch  uint64
	guards []context.Context // the destination and, for next episode, the source
	// noPause is a next-episode job: a playback does not stop its fill.
	noPause bool
}

func blocked(ctx context.Context) bool { return ctx != nil && ctx.Err() != nil }

func (j *job) policyBlocked() bool {
	for _, ctx := range j.guards {
		if blocked(ctx) {
			return true
		}
	}
	return false
}

func (j *job) policyCancelled() bool {
	for _, ctx := range j.guards {
		if warmup.PolicyCancelled(ctx) {
			return true
		}
	}
	return false
}

// nextJob is one next-episode fill waiting for the next-episode worker.
type nextJob struct {
	ticket *NextTicket
	j      *job
	f      *file
	done   func()
}

// nextQueueMax bounds the waiting next-episode fills. The daemon keeps one in flight
// per playing show, so this only matters with several shows playing at once.
const nextQueueMax = 8

// Warmer is the queue and its workers. A nil *Warmer ignores Add and Cancel and reports
// zeroed stats.
type Warmer struct {
	d         Deps
	nextQueue []nextJob // under mu
	nextReady *sync.Cond
	nextWork  atomic.Int32
	attempts  atomic.Int32
	ctx       context.Context
	cancel    context.CancelFunc

	mu      sync.Mutex
	cond    *sync.Cond
	pending map[string]*job // queued work by hash, merged
	fifo    []string        // hashes of pending, oldest first
	running map[string]*job // a worker never takes a hash that is running
	queued  int             // files in pending
	tomb    map[string]bool // removed hashes, until a later Add of the same hash
	epoch   map[string]uint64
	paused  bool // ordinary queue, for playback or memory pressure
	closed  bool
	noRoom  bool            // a catch-up file found no room; the feeder reads and resets it
	refused map[string]bool // hashes WakeStored refused as not stored, until a later Add

	playbackPaused bool // under mu, the reason reported by Stats

	// recMu is held while an attempt writes its records; Cancel passes through it.
	recMu sync.Mutex

	protectMu sync.RWMutex
	protected map[warmup.FileKey]int

	smu           sync.Mutex
	fills         map[string]map[string]int64 // by trigger, then outcome
	headBytes     map[string]int64            // by trigger
	tailBytes     map[string]int64
	cacheFailures map[string]int64

	retriesScheduled, retriesStarted, retriesExhausted atomic.Int64
}

// New starts the workers. They end when d.Stop closes.
func New(d Deps) *Warmer {
	if d.Workers <= 0 {
		d.Workers = 2
	}
	if d.MaxQueued <= 0 {
		d.MaxQueued = 4096
	}
	if d.RetryDelays == nil {
		d.RetryDelays = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}
	}
	if d.ResumePoll <= 0 {
		d.ResumePoll = 5 * time.Second
	}
	if d.EvictWait <= 0 {
		d.EvictWait = time.Second
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = func(string) {}
	}
	if d.Classify == nil {
		d.Classify = func(string) string { return "timeout" }
	}
	if d.EvictedSince == nil {
		d.EvictedSince = func(warmup.FileKey, time.Time) bool { return false }
	}
	w := &Warmer{
		d: d, pending: map[string]*job{}, running: map[string]*job{}, tomb: map[string]bool{},
		epoch: map[string]uint64{}, protected: map[warmup.FileKey]int{}, refused: map[string]bool{},
		fills: map[string]map[string]int64{}, headBytes: map[string]int64{}, tailBytes: map[string]int64{},
		cacheFailures: zeroed(CacheFailureReasons),
	}
	for _, t := range Triggers {
		w.fills[t] = zeroed(Outcomes)
	}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	w.cond = sync.NewCond(&w.mu)
	w.nextReady = sync.NewCond(&w.mu)
	go func() {
		<-d.Stop
		w.mu.Lock()
		w.closed = true
		w.nextReady.Signal() // drain accepted callbacks without starting more fills
		w.cond.Broadcast()
		w.mu.Unlock()
		w.cancel()
	}()
	for i := 0; i < d.Workers; i++ {
		go w.worker()
	}
	go w.nextWorker()
	return w
}

func zeroed(keys []string) map[string]int64 {
	m := make(map[string]int64, len(keys))
	for _, k := range keys {
		m[k] = 0
	}
	return m
}

func (w *Warmer) warmContext(hash string) context.Context {
	if w.d.WarmContext == nil {
		return nil
	}
	return w.d.WarmContext(hash)
}

func (w *Warmer) skip(trigger string, files int) {
	if w.d.PolicySkipped != nil {
		w.d.PolicySkipped(trigger, files)
	}
}

// Add queues the files of an added title. It enqueues in memory, after Deps.Queued has
// marked the files (the one write it can wait for). It does nothing while the switch is
// off. Calls for one hash merge, so a pack filed
// episode by episode loses no file, and a later Add clears a removal's tombstone.
func (w *Warmer) Add(hash string, files []File) {
	if w == nil || !w.d.Enabled() {
		return
	}
	hash = strings.ToLower(hash)
	guard := w.warmContext(hash)
	if blocked(guard) {
		if warmup.PolicyCancelled(guard) {
			w.skip(Trigger, len(files))
		}
		return
	}
	if w.d.Queued != nil {
		var keys []warmup.FileKey
		for _, f := range files {
			if f.Size > 0 && f.Index >= 0 {
				keys = append(keys, warmup.FileKey{Hash: hash, FileIdx: f.Index})
			}
		}
		if len(keys) > 0 {
			w.d.Queued(keys)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if blocked(guard) {
		if warmup.PolicyCancelled(guard) {
			w.skip(Trigger, len(files))
		}
		return
	}
	w.markAddedLocked(hash)
	w.enqueueFilesLocked(hash, files, Trigger, guard)
}

// MarkAdded clears removal and missing-record state for a successfully filed
// release without scheduling work. The removal epoch still rejects older jobs.
func (w *Warmer) MarkAdded(hash string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.markAddedLocked(strings.ToLower(hash))
	w.mu.Unlock()
}

func (w *Warmer) markAddedLocked(hash string) {
	delete(w.tomb, hash)
	delete(w.refused, hash)
}

// AddCatchup queues files of the library that were never warmed (Readiness step 3) and
// returns how many it took, queued already included. Unlike Add it never clears a
// removal's tombstone: a removed hash is not a candidate. A file of the hash that warm
// on add has queued stays an add file. The Feeder (catchup.go) is its only caller.
func (w *Warmer) AddCatchup(hash string, files []File, earlier ...context.Context) int {
	if w == nil || !w.d.Enabled() {
		return 0
	}
	hash = strings.ToLower(hash)
	guard := w.warmContext(hash)
	if len(earlier) > 0 && earlier[0] != nil {
		guard = earlier[0]
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.tomb[hash] {
		return 0
	}
	return w.enqueueFilesLocked(hash, files, TriggerCatchup, guard)
}

// RetryFile checks admission or queues a single file through the normal worker.
func (w *Warmer) RetryFile(hash string, f File, execute bool) string {
	if w == nil || !w.d.Enabled() {
		return "warmup_unavailable"
	}
	guard := w.warmContext(hash)
	w.mu.Lock()
	defer w.mu.Unlock()
	if blocked(guard) || w.closed || w.tomb[hash] || w.refused[hash] {
		return "warmup_unavailable"
	}
	if w.running[hash] != nil || w.protect(warmup.FileKey{Hash: hash, FileIdx: f.Index}) {
		return "warmup_busy"
	}
	if pending := w.pending[hash]; pending != nil {
		for _, file := range pending.files {
			if file.idx == f.Index {
				return "warmup_pending"
			}
		}
	}
	if w.queued >= w.d.MaxQueued {
		return "warmup_queue_full"
	}
	if execute && w.enqueueFilesLocked(hash, []File{f}, TriggerManual, guard) != 1 {
		return "warmup_unavailable"
	}
	return ""
}

// FileProtected reports whether a worker is filling the exact cache key.
func (w *Warmer) FileProtected(key warmup.FileKey) bool {
	return w != nil && w.protect(key)
}

// AddNext queues one file for a next-episode fill (roadmap step 23) and reports whether
// it took it. The fill runs on its own worker, one at a time, and a playback does not
// pause it: that is its purpose. It never evicts (EvictNone), and a cache-side failure
// is not retried. A removed hash is not a candidate, like AddCatchup's. done, if set,
// runs once when the fill is over, whatever its outcome; it is not called when AddNext
// reports false. The caller can supply policy guards captured before it checked cache
// room, including the playing episode's release.
func (w *Warmer) AddNext(hash string, f File, done func(), guards ...context.Context) bool {
	return w.AddNextGuarded(hash, f, nil, done, guards...)
}

// AddNextGuarded gives the caller a queue-only withdrawal ticket. Pass a
// fresh ticket per request. Admission and completion follow AddNext.
func (w *Warmer) AddNextGuarded(hash string, f File, ticket *NextTicket, done func(), guards ...context.Context) bool {
	if w == nil || w.nextReady == nil || !w.d.Enabled() || f.Size <= 0 || f.Index < 0 {
		return false
	}
	hash = strings.ToLower(hash)
	j := &job{hash: hash, noPause: true, guards: append([]context.Context{w.warmContext(hash)}, guards...)}
	w.mu.Lock()
	if w.closed || w.stopRequested() || w.tomb[hash] || ticket.Withdrawn() {
		w.mu.Unlock()
		return false
	}
	if j.policyBlocked() {
		w.mu.Unlock()
		if j.policyCancelled() {
			w.skip(TriggerNext, 1)
		}
		return false
	}
	j.epoch = w.epoch[hash]
	defer w.mu.Unlock()
	if len(w.nextQueue) == nextQueueMax {
		w.count(TriggerNext, OutcomeDroppedQueueFull, 1)
		return false
	}
	w.nextWork.Add(1)
	w.nextQueue = append(w.nextQueue, nextJob{
		j:      j,
		f:      &file{idx: f.Index, size: f.Size, trigger: TriggerNext},
		done:   done,
		ticket: ticket,
	})
	w.nextReady.Signal()
	return true
}

// nextWorker drains accepted callbacks on shutdown. Use the same lock as
// withdrawal so pruning the queue cannot reorder the surviving requests.
func (w *Warmer) nextWorker() {
	for {
		w.mu.Lock()
		for len(w.nextQueue) == 0 && !w.closed {
			w.nextReady.Wait()
		}
		if len(w.nextQueue) == 0 {
			w.mu.Unlock()
			return
		}
		nj := w.nextQueue[0]
		w.nextQueue = slices.Delete(w.nextQueue, 0, 1)
		w.mu.Unlock()
		w.runNext(nj)
	}
}

func (w *Warmer) finishNext(nj nextJob) {
	defer w.nextWork.Add(-1)
	if nj.done != nil {
		nj.done()
	}
}

// DiscardWithdrawnNext releases queue slots even behind a busy worker.
// It never consults or changes ordinary jobs, removal epochs or policy.
func (w *Warmer) DiscardWithdrawnNext() {
	if w != nil {
		w.sweepNext(false)
	}
}

// A long pressure pause must not pin cancelled shows behind the waiting one.
func (w *Warmer) sweepNext(includePolicy bool) {
	var stale []nextJob
	w.mu.Lock()
	if w.closed || w.stopRequested() {
		w.mu.Unlock()
		return
	}
	keep := w.nextQueue[:0]
	for _, nj := range w.nextQueue {
		if nj.ticket.Withdrawn() || (includePolicy && w.cancelledLocked(nj.j)) {
			stale = append(stale, nj)
		} else {
			keep = append(keep, nj)
		}
	}
	clear(w.nextQueue[len(keep):])
	w.nextQueue = keep
	w.mu.Unlock()
	for _, nj := range stale {
		if nj.j.policyCancelled() {
			w.skip(TriggerNext, 1)
		}
		w.finishNext(nj)
	}
}

func (w *Warmer) runNext(nj nextJob) {
	defer w.finishNext(nj)
	var withdrawn <-chan struct{}
	if nj.ticket != nil {
		withdrawn = nj.ticket.done
	}
	nj.j.files = []*file{nj.f}
	nj.j.all = []warmup.FileKey{{Hash: nj.j.hash, FileIdx: nj.f.idx}}
	for {
		if w.isClosed() || !w.d.Enabled() {
			return
		}
		if w.cancelled(nj.j) {
			w.abandon(nj.j)
			return
		}
		if !w.memoryPressure() {
			if !nj.ticket.dispatch() {
				return
			}
			w.setProtected(nj.j, 1)
			act := w.attemptSafe(nj.j, nj.f)
			w.setProtected(nj.j, -1)
			if act == actCancelled {
				w.abandon(nj.j)
			}
			if act != actRequeue {
				return
			}
		}
		// Keep the same file and guards on this worker. The ordinary
		// queue would prevent it from resuming during playback.
		select {
		case <-w.d.Stop:
			return
		case <-withdrawn:
			return
		case <-time.After(w.d.ResumePoll):
			w.sweepNext(true)
		}
	}
}

// NextBusy includes both queued and running next-episode warming.
func (w *Warmer) NextBusy() bool { return w != nil && w.nextWork.Load() > 0 }

// enqueueFilesLocked queues the valid files for the hash under the trigger, counts the
// ones the full queue dropped, and returns how many it took.
func (w *Warmer) enqueueFilesLocked(hash string, files []File, trigger string, guard context.Context) int {
	if blocked(guard) {
		if warmup.PolicyCancelled(guard) {
			w.skip(trigger, len(files))
		}
		return 0
	}
	dropped, taken := 0, 0
	for _, f := range files {
		if f.Size <= 0 || f.Index < 0 {
			continue
		}
		path := ""
		if trigger == Trigger {
			path = f.Path
		}
		if w.enqueueLocked(hash, &file{idx: f.Index, size: f.Size, path: path, trigger: trigger}, guard, trigger == Trigger) {
			taken++
		} else {
			dropped++
		}
	}
	w.count(trigger, OutcomeDroppedQueueFull, dropped)
	w.cond.Broadcast()
	return taken
}

// enqueueLocked adds one file to the hash's pending job, creating it. It reports false
// when the queue is full. A file already queued for the hash is kept as it is, except
// that an add of a file queued by catch-up upgrades it to the add trigger.
// A new add can refresh the stub path. A delayed retry keeps any newer path.
func (w *Warmer) enqueueLocked(hash string, f *file, guard context.Context, freshAdd bool) bool {
	j := w.pending[hash]
	if j != nil {
		for _, q := range j.files {
			if q.idx == f.idx {
				if q.trigger == TriggerCatchup && f.trigger == Trigger {
					q.trigger = Trigger
				}
				if f.path != "" && (freshAdd || q.path == "") {
					q.path = f.path
				}
				return true
			}
		}
	}
	if w.queued >= w.d.MaxQueued {
		return false
	}
	if j == nil {
		j = &job{hash: hash, epoch: w.epoch[hash], guards: []context.Context{guard}}
		w.pending[hash] = j
		w.fifo = append(w.fifo, hash)
	}
	at := len(j.files)
	if f.trigger == Trigger { // an add file goes ahead of the catch-up files
		for i, q := range j.files {
			if q.trigger == TriggerCatchup {
				at = i
				break
			}
		}
	}
	j.files = append(j.files, nil)
	copy(j.files[at+1:], j.files[at:])
	j.files[at] = f
	w.queued++
	return true
}

// Cancel is a removal of the hash: its queued files go, a running fill stops, nothing
// more is recorded or woken for it until a later Add of the same hash. A nil Warmer is
// a no-op.
func (w *Warmer) Cancel(hash string) {
	if w == nil {
		return
	}
	hash = strings.ToLower(hash)
	w.mu.Lock()
	w.tomb[hash] = true
	w.epoch[hash]++
	w.dropPendingLocked(hash)
	w.mu.Unlock()
	// An attempt writing its records finishes first, so the forget that follows this
	// call, and the library's delete of the per-torrent row, come after them.
	w.recMu.Lock()
	w.recMu.Unlock() //nolint:staticcheck // a barrier, not a critical section
}

// DiscardBlocked removes queued files for an invalidated policy context. Running
// work and delayed retries observe that same cancellation. Unlike Cancel it
// creates no removal tombstone and leaves cache and records alone.
func (w *Warmer) DiscardBlocked(hash string) {
	if w == nil {
		return
	}
	hash = strings.ToLower(hash)
	w.mu.Lock()
	if j := w.pending[hash]; j != nil && j.policyBlocked() {
		w.skipCancelledJob(j)
		w.dropPendingLocked(hash)
	}
	w.mu.Unlock()
}

func (w *Warmer) dropPendingLocked(hash string) {
	if j := w.pending[hash]; j != nil {
		w.queued -= len(j.files)
		delete(w.pending, hash)
		for i, h := range w.fifo {
			if h == hash {
				w.fifo = append(w.fifo[:i], w.fifo[i+1:]...)
				break
			}
		}
	}
}

// Stats returns a snapshot. A nil Warmer reports every series at 0.
func (w *Warmer) Stats() Stats {
	if w == nil {
		st := Stats{Fills: zeroed(Outcomes), CacheFailures: zeroed(CacheFailureReasons),
			ByTrigger: map[string]TriggerStats{}}
		for _, t := range Triggers {
			st.ByTrigger[t] = TriggerStats{Fills: zeroed(Outcomes)}
		}
		return st
	}
	st := Stats{Fills: zeroed(Outcomes), CacheFailures: map[string]int64{}, ByTrigger: map[string]TriggerStats{}}
	w.smu.Lock()
	for _, t := range Triggers {
		ts := TriggerStats{Fills: map[string]int64{}, HeadBytes: w.headBytes[t], TailBytes: w.tailBytes[t]}
		for k, v := range w.fills[t] {
			ts.Fills[k] = v
			st.Fills[k] += v
		}
		st.ByTrigger[t] = ts
		st.HeadBytes += ts.HeadBytes
		st.TailBytes += ts.TailBytes
	}
	for k, v := range w.cacheFailures {
		st.CacheFailures[k] = v
	}
	w.smu.Unlock()
	w.mu.Lock()
	st.QueueFiles, st.Paused = w.queued, w.playbackPaused
	w.mu.Unlock()
	st.RetriesStarted = w.retriesStarted.Load()
	st.RetriesScheduled = w.retriesScheduled.Load()
	st.RetriesExhausted = w.retriesExhausted.Load()
	return st
}

func (w *Warmer) count(trigger, outcome string, n int) {
	if n == 0 {
		return
	}
	w.smu.Lock()
	w.fills[trigger][outcome] += int64(n)
	w.smu.Unlock()
}

// Idle reports that nothing is queued or running and no pause or playback is on: the moment the
// catch-up feeder may hand in the next hash. A nil Warmer is idle.
func (w *Warmer) Idle() bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	idle := w.queued == 0 && len(w.running) == 0 && !w.paused
	w.mu.Unlock()
	// paused is set only when a worker polls, and none does with an empty queue.
	return idle && !w.d.PlaybackOpen() && !w.memoryPressure()
}

// Filling reports actual warmup work, even as a playback pause is taking
// effect. Queued work waiting for playback to end does not hold this gate.
func (w *Warmer) Filling() bool {
	return w != nil && (w.attempts.Load() > 0 || w.NextBusy())
}

// NoRoom reports that catch-up could not make room since ResetNoRoom.
func (w *Warmer) NoRoom() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.noRoom
}

// ResetNoRoom lowers the NoRoom flag; the feeder does it when a pass starts.
func (w *Warmer) ResetNoRoom() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.noRoom = false
	w.mu.Unlock()
}

// NotStored reports that WakeStored refused the hash as not stored in this process,
// until a later Add of it. A busy or failed wake does not set it.
func (w *Warmer) NotStored(hash string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.refused[strings.ToLower(hash)]
}

// cancelledLocked reports removal or policy cancellation since the job was queued.
// A later Add or a return to normal cannot revive it.
func (w *Warmer) cancelledLocked(j *job) bool {
	return w.removedLocked(j) || j.policyBlocked()
}

func (w *Warmer) removedLocked(j *job) bool {
	return w.tomb[j.hash] || w.epoch[j.hash] != j.epoch
}

func (w *Warmer) cancelled(j *job) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cancelledLocked(j)
}

// Stop may have closed before the shutdown goroutine has taken mu.
func (w *Warmer) stopRequested() bool {
	select {
	case <-w.d.Stop:
		return true
	default:
		return false
	}
}

func (w *Warmer) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed || w.stopRequested()
}

func (w *Warmer) memoryPressure() bool {
	return w.d.MemoryPressure != nil && w.d.MemoryPressure()
}

// Recheck after preflight and wake. Only ordinary work uses the shared pause.
func (w *Warmer) deferForMemory(j *job) bool {
	if !w.memoryPressure() {
		return false
	}
	if !j.noPause {
		w.pause(false)
	}
	return true
}

// pause starts a pause if none is on; the resume loop ends it.
func (w *Warmer) pause(playback bool) {
	w.mu.Lock()
	start := !w.paused && !w.closed
	if start {
		w.paused, w.playbackPaused = true, playback
	}
	w.mu.Unlock()
	if start {
		go w.resumeLoop()
	}
}

// Both playback and pressure must be clear on two polls a ResumePoll apart.
func (w *Warmer) resumeLoop() {
	clearPolls := 0
	for clearPolls < 2 {
		select {
		case <-w.d.Stop:
			return
		case <-time.After(w.d.ResumePoll):
		}
		if playback := w.d.PlaybackOpen(); playback || w.memoryPressure() {
			w.mu.Lock()
			w.playbackPaused = playback
			w.mu.Unlock()
			clearPolls = 0
		} else {
			clearPolls++
		}
	}
	w.mu.Lock()
	w.paused, w.playbackPaused = false, false
	w.cond.Broadcast()
	w.mu.Unlock()
}

// pausedNow reports a pause, starting one for playback or pressure.
func (w *Warmer) pausedNow() bool {
	w.mu.Lock()
	p := w.paused
	w.mu.Unlock()
	if p {
		return true
	}
	if playback := w.d.PlaybackOpen(); playback || w.memoryPressure() {
		w.pause(playback)
		return true
	}
	return false
}

func (w *Warmer) protect(k warmup.FileKey) bool {
	w.protectMu.RLock()
	defer w.protectMu.RUnlock()
	k.Hash = strings.ToLower(k.Hash)
	return w.protected[k] > 0
}

func (w *Warmer) setProtected(j *job, delta int) {
	warmup.UpdateEvictionProtection(func() {
		w.protectMu.Lock()
		for _, k := range j.all {
			w.protected[k] += delta
			if w.protected[k] <= 0 {
				delete(w.protected, k)
			}
		}
		w.protectMu.Unlock()
	})
}

func (w *Warmer) worker() {
	for {
		j := w.next()
		if j == nil {
			return
		}
		w.runJob(j)
		w.mu.Lock()
		delete(w.running, j.hash)
		w.cond.Broadcast()
		w.mu.Unlock()
		w.setProtected(j, -1)
	}
}

// takeableLocked is the index in fifo of the oldest hash no worker has, or -1.
func (w *Warmer) takeableLocked() int {
	for i, h := range w.fifo {
		if w.running[h] == nil {
			return i
		}
	}
	return -1
}

// next blocks until a job can run: work is queued for a hash nobody has, no pause is on
// and no playback is open. It returns nil at shutdown.
func (w *Warmer) next() *job {
	for {
		w.mu.Lock()
		for !w.closed && (w.paused || w.takeableLocked() < 0) {
			w.cond.Wait()
		}
		closed := w.closed
		w.mu.Unlock()
		if closed {
			return nil
		}
		if w.pausedNow() {
			continue
		}
		w.mu.Lock()
		i := w.takeableLocked()
		if w.closed || w.paused || i < 0 {
			w.mu.Unlock()
			continue
		}
		hash := w.fifo[i]
		w.fifo = append(w.fifo[:i], w.fifo[i+1:]...)
		j := w.pending[hash]
		delete(w.pending, hash)
		w.queued -= len(j.files)
		w.running[hash] = j
		j.all = make([]warmup.FileKey, len(j.files))
		for n, f := range j.files {
			j.all[n] = warmup.FileKey{Hash: hash, FileIdx: f.idx}
		}
		w.mu.Unlock()
		w.setProtected(j, 1)
		return j
	}
}

type action int

const (
	actNext        action = iota // the file is done: go on
	actRequeue                   // paused: put this file and the rest back
	actSkipRest                  // the swarm or the wake failed: leave the job's other files
	actSkipCatchup               // a catch-up file found no room: leave the job's other catch-up files
	actCancelled                 // the hash was removed or the policy cancelled this job
	actClosed                    // shutdown
)

func (w *Warmer) runJob(j *job) {
	for len(j.files) > 0 {
		if w.isClosed() {
			return
		}
		if !w.d.Enabled() {
			return // switched off: the rest of the queue is dropped
		}
		if w.cancelled(j) {
			w.abandon(j)
			return
		}
		if w.pausedNow() {
			w.requeue(j)
			return
		}
		switch w.attemptSafe(j, j.files[0]) {
		case actNext:
			j.files = j.files[1:]
		case actRequeue:
			w.requeue(j)
			return
		case actSkipRest:
			// The files left behind are counted, so the outcomes add up to the files
			// queued. Not when the switch was turned off: that drops the queue.
			if w.d.Enabled() {
				for _, q := range j.files[1:] {
					w.count(q.trigger, OutcomeSkipped, 1)
				}
			}
			return
		case actSkipCatchup:
			// Catch-up could not make room. An add file merged into
			// this job may still evict under its own policy, so only the catch-up
			// files are left.
			var keep []*file
			skipped := 0
			for _, q := range j.files[1:] {
				if q.trigger == TriggerCatchup {
					skipped++
				} else {
					keep = append(keep, q)
				}
			}
			if w.d.Enabled() {
				w.count(TriggerCatchup, OutcomeSkipped, skipped)
			}
			j.files = keep
		case actClosed:
			return
		case actCancelled:
			w.abandon(j)
			return
		}
	}
}

func (w *Warmer) abandon(j *job) {
	w.skipCancelledJob(j)
	w.cleanup(j)
}

func (w *Warmer) skipCancelledJob(j *job) {
	if j.policyCancelled() {
		for _, f := range j.files {
			w.skip(f.trigger, 1)
		}
	}
}

// cleanup removes the cache files of a hash whose removal this job outlived: the fill
// may have written after the removal deleted them. A later Add of the same hash clears
// the tombstone, and then the files belong to the new torrent.
func (w *Warmer) cleanup(j *job) {
	w.mu.Lock()
	tomb := w.tomb[j.hash]
	w.mu.Unlock()
	if tomb {
		w.d.RemoveCache(j.hash)
	}
}

// requeue puts the job's remaining files back at the front of the queue, keeping each
// file's delivery tally.
func (w *Warmer) requeue(j *job) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.cancelledLocked(j) {
		w.skipCancelledJob(j)
		return
	}
	p := w.pending[j.hash]
	if p == nil {
		p = &job{hash: j.hash, epoch: j.epoch, guards: j.guards}
		w.pending[j.hash] = p
		w.fifo = append([]string{j.hash}, w.fifo...)
	}
	queued := map[int]*file{}
	for _, f := range p.files {
		queued[f.idx] = f
	}
	var front []*file
	for _, f := range j.files {
		if q := queued[f.idx]; q != nil {
			if f.delivered.After(q.delivered) {
				q.delivered = f.delivered
			}
			if f.trigger == Trigger {
				q.trigger = Trigger // an add file is never handed down to catch-up
				if q.path == "" {
					q.path = f.path
				}
			}
			continue
		}
		front = append(front, f)
	}
	p.files = append(front, p.files...)
	w.queued += len(front)
}

// scheduleRetry queues the file again after the next delay of the backoff, unless the
// schedule is spent.
func (w *Warmer) scheduleRetry(j *job, f *file) {
	if f.retries >= len(w.d.RetryDelays) {
		w.retriesExhausted.Add(1)
		return
	}
	delay := w.d.RetryDelays[f.retries]
	f.retries++
	f.retryPending = true
	w.retriesScheduled.Add(1)
	time.AfterFunc(delay, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.closed || w.cancelledLocked(j) {
			if j.policyCancelled() {
				w.skip(f.trigger, 1)
			}
			return
		}
		if !w.enqueueLocked(j.hash, f, j.guards[0], false) {
			w.count(f.trigger, OutcomeDroppedQueueFull, 1)
			return
		}
		w.cond.Broadcast()
	})
}

// record counts the outcome and writes the records, unless the hash was removed. Cancel
// waits for it, so a removal's forget comes after the records.
func (w *Warmer) record(j *job, f *file, u Update, outcome string, retry, stampSwarm bool) bool {
	w.recMu.Lock()
	defer w.recMu.Unlock()
	if w.cancelled(j) {
		return false
	}
	w.count(f.trigger, outcome, 1)
	if retry {
		w.smu.Lock()
		w.cacheFailures[u.Cache]++
		w.smu.Unlock()
		w.scheduleRetry(j, f)
	}
	u.ClearQueued = true // any outcome ends the queued mark
	w.d.Record(u)
	if stampSwarm {
		w.d.SwarmRead(j.hash, f.delivered)
	}
	return true
}

// attemptSafe is attempt with a recover: the fill calls into the engine on a bare
// goroutine, and a panic there must not take the daemon down.
func (w *Warmer) attemptSafe(j *job, f *file) (act action) {
	w.attempts.Add(1)
	defer w.attempts.Add(-1)
	defer func() {
		if r := recover(); r != nil {
			w.d.Log(fmt.Sprintf("WARNING: warm (%s): recovered on %s/%d: %v", f.trigger, j.hash, f.idx, r))
			act = actSkipRest
		}
	}()
	return w.attempt(j, f)
}

// afterAddFill is independent of the recorded fill and holds no warmer lock.
func (w *Warmer) afterAddFill(j *job, f *file, key warmup.FileKey) {
	if w.d.AfterAddFill == nil || f.path == "" {
		return
	}
	defer func() {
		if recover() != nil {
			w.d.Log("WARNING: warm add follow-up panicked")
		}
	}()
	stop := func() bool {
		select {
		case <-w.d.Stop:
			return true
		default:
			return w.stopFill(j)
		}
	}
	if !stop() {
		w.d.AfterAddFill(key, f.size, f.path, stop)
	}
}

// stopFill is the Stop func of a fill.
func (w *Warmer) stopFill(j *job) bool {
	if w.isClosed() || w.cancelled(j) || !w.d.Enabled() {
		return true
	}
	return !j.noPause && w.pausedNow()
}

// wake gives the engine the worker's shutdown context and the job's policy
// cancellations. An already-running engine call can finish an issued request,
// but cancelling its wait releases the worker and prevents a subsequent fill.
func (w *Warmer) wake(j *job) error {
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	for _, guard := range j.guards {
		if guard == nil {
			continue
		}
		stop := context.AfterFunc(guard, cancel)
		defer stop()
		if blocked(guard) {
			cancel()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.d.WakeStored(ctx, j.hash)
}

// evictedSince polls the eviction mark for up to EvictWait: the evictor sets it after it
// drops its locks, so a fill can see the file gone before the mark exists.
func (w *Warmer) evictedSince(k warmup.FileKey, since time.Time) bool {
	deadline := time.Now().Add(w.d.EvictWait)
	step := max(w.d.EvictWait/20, time.Millisecond)
	for {
		if w.d.EvictedSince(k, since) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(step)
	}
}

type logLine struct {
	Hash            string  `json:"hash"`
	File            int     `json:"file"`
	Trigger         string  `json:"trigger"`
	Outcome         string  `json:"outcome"`
	Cache           string  `json:"cache"`
	Reason          string  `json:"reason"`
	HeadBytes       int64   `json:"head_bytes"`
	TailBytes       int64   `json:"tail_bytes"`
	DeliveredPieces int     `json:"delivered_pieces"`
	DeliveredAt     *string `json:"delivered_at"`
	Evicted         int     `json:"evicted"`
	DurationMS      int64   `json:"duration_ms"`
}

func (w *Warmer) logAttempt(l logLine, delivered time.Time, started time.Time) {
	if !delivered.IsZero() {
		s := delivered.UTC().Format(time.RFC3339)
		l.DeliveredAt = &s
	}
	l.DurationMS = time.Since(started).Milliseconds()
	b, err := json.Marshal(l)
	if err != nil {
		return
	}
	w.d.Log("[Warm] " + string(b))
}

func (w *Warmer) policyFor(trigger string) warmup.EvictPolicy {
	if trigger == Trigger || (trigger == TriggerCatchup &&
		w.d.CatchupEverPlayed != nil &&
		w.d.CatchupEvictNeverPlayed != nil && w.d.CatchupEvictNeverPlayed()) {
		return w.d.Policy()
	}
	return warmup.EvictNone
}

func (w *Warmer) protectFor(trigger string, policy warmup.EvictPolicy) func(warmup.FileKey) bool {
	if trigger == TriggerCatchup && policy == warmup.EvictNeverPlayed {
		return w.ProtectSharedCache
	}
	return w.protect
}

// ProtectSharedCache applies the same checks to catch-up and loan recovery.
// A fetch can outlive the last recorded play. Recheck the policy under the
// eviction gate and protect every key if the play history is unavailable.
func (w *Warmer) ProtectSharedCache(k warmup.FileKey) bool {
	return w == nil || w.d.Policy == nil || w.policyFor(TriggerCatchup) != warmup.EvictNeverPlayed ||
		w.protect(k) || w.d.CatchupEverPlayed(k)
}

// preflight runs before any wake for catch-up and next-episode files. RoomOnly
// checks whether the windows are warm and whether the policy could make room. It
// returns warm when both windows are complete (the caller records cache=cached and
// wakes nothing). It returns done with an action when the job's file is over: no room
// (nothing recorded, flag raised, the job's other catch-up files left) or a removal.
// Any other error is returned: the attempt wakes nothing and records it as a
// cache-side failure.
func (w *Warmer) preflight(j *job, f *file, key warmup.FileKey, line *logLine, started time.Time) (warm bool, preErr error, act action, done bool) {
	policy := w.policyFor(f.trigger)
	res, err := w.d.Fill(warmup.FillRequest{
		Key: key, FileSize: f.size, Policy: policy, Trigger: f.trigger,
		Protect: w.protectFor(f.trigger, policy), RoomOnly: true, Stop: j.policyBlocked,
	})
	switch {
	case w.cancelled(j):
		line.Outcome = "cancelled"
		w.logAttempt(*line, f.delivered, started)
		return false, nil, actCancelled, true
	case errors.Is(err, warmup.ErrNoRoom):
		return false, nil, w.catchupNoRoom(f, line, started), true
	case err != nil:
		return false, err, actNext, false
	}
	return res.AlreadyWarm, nil, actNext, false
}

// catchupNoRoom ends a catch-up file that could not make room.
// The full quota says nothing about the file: it counts the outcome, records
// nothing (no cache state, above all not dropped_no_evidence), raises the flag for the
// feeder and leaves the job's other catch-up files (add files of the job still run).
func (w *Warmer) catchupNoRoom(f *file, line *logLine, started time.Time) action {
	w.count(f.trigger, OutcomeNoRoom, 1)
	if f.trigger == TriggerCatchup { // a next-episode fill does not end a catch-up pass
		w.mu.Lock()
		w.noRoom = true
		w.mu.Unlock()
	}
	line.Outcome = OutcomeNoRoom
	w.logAttempt(*line, f.delivered, started)
	if f.trigger == TriggerManual {
		return actNext
	}
	return actSkipCatchup
}

// attempt warms one file: wake if needed, fill, then record the outcome. A catch-up
// file is first checked by preflight, so nothing is woken for a warm file or a full
// quota with insufficient reclaimable space.
func (w *Warmer) attempt(j *job, f *file) action {
	if w.cancelled(j) {
		return actCancelled
	}
	if f.retryPending {
		f.retryPending = false
		w.retriesStarted.Add(1)
	}
	key := warmup.FileKey{Hash: j.hash, FileIdx: f.idx}
	started := time.Now()
	line := logLine{Hash: j.hash, File: f.idx, Trigger: f.trigger}
	needsPreflight := f.trigger != Trigger

	var pre warmup.FillResult
	var preErr error
	warm := false
	if needsPreflight {
		var act action
		var done bool
		if warm, preErr, act, done = w.preflight(j, f, key, &line, started); done {
			return act
		}
		pre = warmup.FillResult{AlreadyWarm: warm}
	}
	settled := warm || preErr != nil // the pre-flight answered: no wake, no fill

	// Wake: only a torrent the engine closed, and only through WakeStored, which
	// refuses a hash it no longer stores. Cancellation is checked on both sides.
	if !settled && !w.d.Live(j.hash) {
		if w.cancelled(j) {
			return actCancelled
		}
		if w.deferForMemory(j) {
			return actRequeue
		}
		if err := w.wake(j); err != nil {
			if w.isClosed() {
				return actClosed
			}
			if w.cancelled(j) {
				return actCancelled
			}
			if errors.Is(err, ErrNotStored) && f.trigger != TriggerManual {
				w.mu.Lock()
				if !w.cancelledLocked(j) {
					w.refused[j.hash] = true
				}
				w.mu.Unlock()
			}
			w.count(f.trigger, OutcomeWakeError, 1)
			line.Outcome, line.Reason = OutcomeWakeError, err.Error()
			w.logAttempt(line, f.delivered, started)
			if f.trigger == TriggerManual {
				return actNext
			}
			return actSkipRest
		}
		if w.cancelled(j) {
			return actCancelled
		}
	}

	attemptAt := w.d.Now()
	res, err := pre, preErr
	nextPressureStop := false
	policy := warmup.EvictNone
	if !settled {
		if w.cancelled(j) {
			return actCancelled
		}
		if w.deferForMemory(j) {
			return actRequeue
		}
		policy = w.policyFor(f.trigger)
		trigger := f.trigger
		if f.trigger == Trigger {
			trigger = warmup.TriggerWarmAdd
		}
		res, err = w.d.Fill(warmup.FillRequest{
			Key: key, FileSize: f.size, Policy: policy, Trigger: trigger,
			Protect: w.protectFor(f.trigger, policy),
			Stop: func() bool {
				if w.stopFill(j) {
					return true
				}
				// Remember why this next fill stopped. Pressure may
				// already be clear by the time the fill returns.
				if j.noPause && w.memoryPressure() {
					nextPressureStop = true
				}
				return nextPressureStop
			},
		})
	}
	w.smu.Lock()
	w.headBytes[f.trigger] += res.HeadBytes
	w.tailBytes[f.trigger] += res.TailBytes
	w.smu.Unlock()
	line.HeadBytes, line.TailBytes, line.DeliveredPieces, line.Evicted = res.HeadBytes, res.TailBytes, res.DeliveredPieces, res.Evicted

	// The delivery time, after every return, errors too: a resumed fill that finds the
	// windows complete from RAM must still carry the evidence of the earlier attempt.
	// A fill that fetched nothing adds none: a scan that filled the windows recorded
	// its own delivery.
	fetched := !(err == nil && (res.AlreadyWarm || res.HeadBytes+res.TailBytes == 0))
	if fetched {
		if at := w.d.DeliveredAt(key, f.size); at.After(f.delivered) {
			f.delivered = at
		}
	}

	if errors.Is(err, warmup.ErrStopped) {
		line.Outcome = "stopped"
		w.logAttempt(line, f.delivered, started)
		switch {
		case w.isClosed():
			return actClosed
		case w.cancelled(j):
			return actCancelled
		case !w.d.Enabled(), j.noPause && !nextPressureStop:
			return actSkipRest
		}
		return actRequeue
	}
	if w.cancelled(j) {
		line.Outcome = "cancelled"
		w.logAttempt(line, f.delivered, started)
		return actCancelled
	}

	if needsPreflight && errors.Is(err, warmup.ErrNoRoom) { // the room went between pre-flight and fill
		return w.catchupNoRoom(f, &line, started)
	}

	u := Update{Key: key, AttemptAt: attemptAt}
	if warm {
		u.AttemptAt = time.Time{} // no attempt ran: the pre-flight found the windows warm
	}
	act := actNext
	retry := false
	stampSwarm := false
	// delivered turns the readability into warmed with the delivery time (a cache-side
	// failure after the swarm delivered is still swarm evidence).
	delivered := func() {
		if !f.delivered.IsZero() {
			u.Readability, u.DeliveredAt, stampSwarm = ReadWarmed, f.delivered, true
		}
	}
	switch {
	case err == nil && !fetched:
		line.Outcome, u.Cache = OutcomeAlreadyWarm, CacheCached
		delivered() // only a delivery this file's own earlier attempt made
	case err == nil:
		line.Outcome, u.Cache = OutcomeWarmed, CacheCached
		if f.delivered.IsZero() {
			line.Outcome, u.Readability = OutcomePresent, ReadPresent
		} else {
			delivered()
		}
	case errors.Is(err, ErrIndexMismatch):
		// Only the attempt time is recorded: catch-up waits its retry period before it
		// looks again, and nothing here counts as a cache failure or a read.
		line.Outcome, line.Reason = OutcomeIndexMismatch, err.Error()
	case errors.Is(err, warmup.ErrNoRoom):
		line.Outcome = OutcomeNoRoom
		u.Cache = CacheDroppedNoEvidence
		if policy == warmup.EvictNeverPlayed {
			u.Cache = CacheDroppedQuota
		}
	case errors.Is(err, warmup.ErrTimeout):
		line.Outcome, u.Readability, u.DeliveredAt = OutcomeFailed, ReadFailed, f.delivered
		line.Reason = w.d.Classify(j.hash)
		if line.Reason == reasonNoPeers || line.Reason == reasonNotActive {
			act = actSkipRest
		}
	case errors.Is(err, warmup.ErrEvicted) && w.evictedSince(key, attemptAt):
		line.Outcome, u.Cache = OutcomeEvicted, CacheEvicted
	case errors.Is(err, warmup.ErrEvicted):
		line.Outcome, u.Cache, retry = OutcomeLost, CacheLost, true
		line.Reason = "evicted without a quota eviction mark"
		delivered()
	default:
		line.Outcome, u.Cache, retry = OutcomeWriteFailed, CacheWriteFailed, true
		line.Reason = err.Error()
		delivered()
	}
	line.Cache = u.Cache
	if f.trigger == TriggerNext || f.trigger == TriggerManual {
		retry = false // the next play or explicit request may ask again
		act = actNext
	}
	if !w.record(j, f, u, line.Outcome, retry, stampSwarm) {
		line.Outcome, line.Cache = "cancelled", ""
		w.logAttempt(line, f.delivered, started)
		return actCancelled
	}
	w.logAttempt(line, f.delivered, started)
	if err == nil && !settled && f.trigger == Trigger {
		w.afterAddFill(j, f, key)
	}
	w.mu.Lock()
	removed := w.removedLocked(j)
	w.mu.Unlock()
	if removed {
		return actCancelled
	}
	return act
}
