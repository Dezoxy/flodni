package daemon

import (
	"context"
	"flodni/internal/gostorm/native"
	"flodni/internal/readahead"
	"flodni/internal/warmup"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// ttffSource identifies which Read() path served the data. Used as histogram key.
type ttffSource uint8

const (
	srcWarmupHead ttffSource = iota
	srcWarmupTail
	srcRACacheHit
	srcRollingHit
	srcFetchBlock
)

func (s ttffSource) String() string {
	switch s {
	case srcWarmupHead:
		return "warmup_head"
	case srcWarmupTail:
		return "warmup_tail"
	case srcRACacheHit:
		return "racache_hit"
	case srcRollingHit:
		return "rolling_hit"
	case srcFetchBlock:
		return "fetch_block"
	}
	return "unknown"
}

// Fixed logarithmic bucket upper bounds, milliseconds. Bucket i covers
// (buckets[i-1], buckets[i]]; the final implicit bucket is (120000,∞). A sample is placed by
// its duration in microseconds, so 1.5 ms is in the 5 ms bucket, not the 1 ms one. Every
// histogram on these bounds has the three above 10 s: the first deep read of a cold title
// takes longer than the old last bound.
var ttffBucketsMS = [...]int64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 3000, 10000, 30000, 60000, 120000}

// TTFFHistogram is a fixed-bucket latency histogram with zero allocations.
// Percentiles are computed on demand by a cumulative scan (O(len(buckets))).
type TTFFHistogram struct {
	buckets [len(ttffBucketsMS) + 1]atomic.Int64
	total   atomic.Int64
	sumUS   atomic.Int64 // microseconds; the sum a Prometheus histogram needs
	maxMS   atomic.Int64
}

func (h *TTFFHistogram) Add(d time.Duration) {
	us := d.Microseconds()
	if us < 0 {
		us = 0
	}
	ms := us / 1000 // whole milliseconds, for Max
	idx := 0
	for idx < len(ttffBucketsMS) && us > ttffBucketsMS[idx]*1000 {
		idx++
	}
	h.buckets[idx].Add(1)
	h.total.Add(1)
	h.sumUS.Add(us)
	for {
		cur := h.maxMS.Load()
		if ms <= cur || h.maxMS.CompareAndSwap(cur, ms) {
			break
		}
	}
}

func (h *TTFFHistogram) Count() int64 { return h.total.Load() }

// snapshot copies the per-bucket counts (not cumulative; the last one is everything
// above the final bound) and the sum in microseconds. Add updates bucket, total and sum as three
// separate atomics, so a scrape taking the count from total could disagree with the
// buckets it just read; callers take the count from these buckets instead.
func (h *TTFFHistogram) snapshot() (counts [len(ttffBucketsMS) + 1]int64, sumUS int64) {
	for i := range h.buckets {
		counts[i] = h.buckets[i].Load()
	}
	return counts, h.sumUS.Load()
}

func (h *TTFFHistogram) Avg() float64 {
	total := h.total.Load()
	if total == 0 {
		return 0
	}
	return float64(h.sumUS.Load()) / 1000 / float64(total)
}

func (h *TTFFHistogram) Max() float64 { return float64(h.maxMS.Load()) }

// Pct returns the bucket upper bound (ms) at which the cumulative count
// reaches p*100% of samples. p must be in [0,1]; the result is an
// approximate snapshot under concurrent Add. The final bucket reports
// Max() as representative.
func (h *TTFFHistogram) Pct(p float64) float64 {
	total := h.total.Load()
	if total == 0 {
		return 0
	}
	// Floored at 1: p*total truncates to 0 for a single sample, and the scan below would
	// then be satisfied by the first (empty) bucket, reporting 1ms whatever the sample was.
	need := int64(p * float64(total))
	if need < 1 {
		need = 1
	}
	var cum int64
	for i := 0; i < len(h.buckets); i++ {
		cum += h.buckets[i].Load()
		if cum >= need {
			if i < len(ttffBucketsMS) {
				return float64(ttffBucketsMS[i])
			}
			return float64(h.maxMS.Load())
		}
	}
	return 0
}

const (
	ttffIdleClose     = 60 * time.Second
	ttffMaxLife       = 30 * time.Minute
	ttffDeepReadOff   = int64(8 << 20) // 8MB: header/seek probes go deeper
	ttffStallDuration = time.Second
	// sessionVerdictFloor: below this a session that served nothing proves nothing,
	// because the caller did not wait out even one full fetch cycle (3 x
	// fetchBlockTimeout = 24s). Measured over 217 sessions: 58% end under 20s, those
	// are scanners reading the header and closing, and a single one falls between 20
	// and 30. Not 30: a failed playback closes right around 30s and the measurement
	// has one-second granularity, so the boundary would cut through the cases that
	// matter most.
	sessionVerdictFloor = 25 * time.Second
)

// TTFFSession tracks one playback open of a virtual MKV (per-path, shared by
// primary/secondary handles like playbackRegistry).
type TTFFSession struct {
	player          dashboardPlayer
	activity        dashboardActivityHistory
	path            string
	size            int64
	hash            string
	fileIndex       int          // the index the stub carries (0 = none), for the session log line
	id              uint64       // process-unique, for the session log and resumed_from
	resumedFrom     uint64       // id of the session this one continues; 0 = a fresh open
	afterPlayEnd    bool         // resumedFrom's session ended a play (stop webhook), so this one starts a new play
	pacedNS         atomic.Int64 // time this session's pump was parked by fill pacing
	warmupHeadReady atomic.Bool
	warmupTailReady atomic.Bool
	// coldEvicted: the session opened with no ready head on a file quota eviction had
	// removed. The webhook that confirms the play counts it, once (see filestate.go).
	coldEvicted atomic.Bool

	openedAt    atomic.Int64 // unixNano
	firstDataAt atomic.Int64 // 0 = unset (CAS-once)
	// When the player first read deep (off>=8MB) or in the tail, not how long 8MB took
	// to arrive: a client that probes the Cues stamps it at once, one that plays from 0
	// only once playback has consumed that much.
	firstDeepReadAt atomic.Int64 // 0 = unset (CAS-once)
	lastReadAt      atomic.Int64
	watchPrevAt     atomic.Int64 // unixNano of the previous served read, 0 = none (creditWatchTime)
	bytesRead       atomic.Int64
	reads           atomic.Int64 // served reads, for /api/sessions
	failedReads     atomic.Int64 // reads that gave up on the swarm, including live range deadlines
	readRangeMu     sync.Mutex   // protects the inner read pair and the successful FUSE range
	lastDelivery    deliveredRange
	lastOff         atomic.Int64 // start offset of previous read; -1 = none
	lastEnd         atomic.Int64 // end of that read (offset + bytes returned); meaningful once lastOff >= 0
	seekCount       atomic.Int64
	stallCount      atomic.Int64
	seekStalls      atomic.Int64 // stalls whose cause was seek, a subset of stallCount
	// seekArmedAt is when the read that last jumped began (unixNano); 0 once the cache
	// has served a read since, or before any jump. See recordRead.
	seekArmedAt   atomic.Int64
	inflight      atomic.Int32 // reads in progress
	inflightSince atomic.Int64 // unixNano the first of them started; 0 when none
	maxStallMS    atomic.Int64
	tailOrDeep    atomic.Bool // read at off>=8MB or inside last 16MB (tail region)

	reopens atomic.Int64 // read-path wakes of a closed torrent, for /api/sessions
	// This session's share of the per-play record (play_record.go): confirmed watch time
	// (what creditWatchTime adds to confirmedPlaybackNS), and the stalls of countStall by
	// origin and role with their summed duration.
	replay atomic.Pointer[playReplay]
	playCounters
	playReported atomic.Bool // this session's numbers are in a play record (closed fold or stop snapshot), once
	playStopped  atomic.Bool // a stop webhook ended the play while this session was open
	// confirmed is sticky: a webhook confirmed the path while the session was open, or
	// it was confirmed at register. The state at close would read false after a stop.
	confirmed atomic.Bool

	// readFailed records an exhausted swarm read or a request deadline that
	// interrupted a live fetch before any bytes arrived. Caller interruptions
	// and deadlines spent waiting for slots or setup are not swarm evidence.
	readFailed atomic.Bool
	// failReason is why the last failed read gave up, classified at that read:
	// by verdict time the engine may have expired the torrent and everything would
	// read as no peers. Nil until a read fails.
	failReason atomic.Pointer[string]
	// servedByNet records that a read was served straight from the swarm
	// (srcFetchBlock). Its counterpart above condemns; this one acquits. Deliberately
	// not bytesRead: that counts what the player received, and the SSD warmup and the
	// read-ahead cache feed it too, so a release nobody is sharing any more would keep
	// clearing its own counter off a 64MB file on local disk.
	servedByNet atomic.Bool

	// Reader budget (reader_budget.go): bytes outside the head and tail windows taken while
	// the file had no confirmed playback, split by the read path that answered (engine
	// or read-ahead cache), for the log line. overMarginAt is when the tally crossed the margin (CAS-once,
	// unixNano); confirmedLateAt is when a playback webhook then confirmed the file.
	unconfirmedSwarm atomic.Int64
	unconfirmedCache atomic.Int64
	unconfirmedFill  atomic.Int64 // pump and prefetch fills past the windows (noteFillAttributed)
	overMarginAt     atomic.Int64
	confirmedLateAt  atomic.Int64
	budgetResolved   atomic.Bool            // sessions_total counted (CAS-once)
	callerPid        atomic.Uint32          // the latest Open's caller, from the FUSE context
	overMarginComm   atomic.Pointer[string] // the caller's process name when the session crossed the margin
	callerUID        atomic.Uint32

	// budgetFloor is the tally when a webhook last confirmed the file: refusal counts
	// from there, so a stopped play does not leave the next reader pre-spent.
	// refusedReads is how many reads the gate refused; confirmedAfterRefusal makes the
	// confirmed-after-refusal counter once per session.
	budgetFloor           atomic.Int64 // the served tally at that moment
	fillFloor             atomic.Int64 // the fill tally at that moment; kept apart so a live toggle of attribute_fills_to_reader is safe
	refusedReads          atomic.Int64
	confirmedAfterRefusal atomic.Bool

	originOpenID uint64       // immutable FUSE generation for Dashboard attribution
	sharedOpens  atomic.Bool  // separate FUSE opens contributed to this Dashboard history
	opening      atomic.Int32 // registered Opens not yet visible in activeHandles
	closeOnce    sync.Once
	closed       atomic.Bool
	finishedPlay *playAcc // set at detach under plays.mu, consumed by closeOnce

	// blockedNS is the sum of the durations of the session's served reads from open up to and
	// including the first deep read (reads after it add nothing); deepConfirmed is the
	// confirmed label (hashConfirmed, as for the stalls) at that read.
	blockedNS     atomic.Int64
	deepConfirmed atomic.Bool
}

// readBegin and readEnd bracket a read, so one that hangs shows (a stall is counted only when
// a read ends). The clock is that of the oldest read in flight.
func (s *TTFFSession) readBegin() {
	if s.inflight.Add(1) == 1 {
		s.inflightSince.Store(time.Now().UnixNano())
	}
}

func (s *TTFFSession) readEnd() {
	if s.inflight.Add(-1) <= 0 {
		s.inflight.Store(0)
		s.inflightSince.Store(0)
	}
}

// stuckFor is how long the oldest read in flight has been running; 0 when none is.
func (s *TTFFSession) stuckFor(now time.Time) time.Duration {
	if s.inflight.Load() <= 0 {
		return 0
	}
	since := s.inflightSince.Load()
	if since == 0 {
		return 0
	}
	return max(now.Sub(time.Unix(0, since)), 0)
}

// An idle close can leave a handle live while a new Open takes the path.
// Check both assignment and completion. A read may span that transition.
func (s *TTFFSession) noteReader(d *deliveryRequest) {
	if d != nil && s.originOpenID != d.openID {
		s.sharedOpens.Store(true)
	}
}

// noteReadInFlight marks a read of path as running and returns the call that ends it.
func noteReadInFlight(path string, d *deliveryRequest) func() {
	if val, ok := sessions.Load(path); ok {
		s := val.(*TTFFSession)
		d.owner = s
		s.noteReader(d)
		s.readBegin()
		return s.readEnd
	}
	return func() {}
}

// recordRead updates session state for one served FUSE read. lastReadAt is
// refreshed on every served read.
//
// It returns the cause to count a stall of this read under. A stall is a seek stall when
// it began after a jump (the seek the session counts: shouldInterruptForSeek, or a jump
// beyond the read-ahead budget from the header) and before the first read the read-ahead
// cache served after that jump, and no more than seekStallWindow after the jump began.
// The jumping read's own stall counts. Every other stall is a playback stall.
func (s *TTFFSession) recordRead(src ttffSource, d time.Duration, n int, off int64) (cause int) {
	return s.recordReadParts(src, d, n, off, nil, 0, nil)
}

// A checked read can combine a verified SSD hit with fresh engine data.
// Split only byte attribution. Progress, seeks and stalls belong to one read.
func (s *TTFFSession) recordReadParts(src ttffSource, d time.Duration, n int, off int64, disk *warmup.CheckedOrigins, ram int, replay *playReplay) (cause int) {
	if s.closed.Load() {
		return stallCausePlayback
	}
	nowN := ttffNow().UnixNano()
	s.lastReadAt.Store(nowN)
	s.creditWatchTime(nowN, replay)
	s.reads.Add(1)
	if s.firstDeepReadAt.Load() == 0 {
		s.blockedNS.Add(max(d.Nanoseconds(), 0))
	}
	jumped := false
	if n > 0 {
		s.firstDataAt.CompareAndSwap(0, nowN)
		s.bytesRead.Add(int64(n))
		s.countRawBytes(src, n, disk, ram)
		if replay != nil {
			replay.countRawBytes(src, n, disk, ram)
			replay.firstDataAt.CompareAndSwap(0, nowN)
			if s.deepRead(off) {
				replay.deep.Store(true)
			}
		}
		s.countUnconfirmed(src, n, off)
		// The source alone is not enough: the fetch path also hands back whatever is
		// already local, and a dead release once returned 38 bytes of residue through
		// it and acquitted itself with them, wiping six recorded failures. A release
		// with no connection has nobody to have answered, whatever came out of the
		// pipe. Stats() is only consulted until the flag is set, so a healthy session
		// pays for it once.
		// Checked repairs may be entirely resident. Never block their
		// completion on engine stats or infer network activity from them.
		p := &s.play
		if replay != nil {
			p = &replay.play
		}
		if disk == nil && src == srcFetchBlock && p.firstSwarm.Load() == 0 && sessionActivePeers(s.hash) > 0 {
			earliestRead(&p.firstSwarm, nowN)
			s.servedByNet.Store(true)
		}
		if s.deepRead(off) {
			s.tailOrDeep.Store(true)
			if s.firstDeepReadAt.CompareAndSwap(0, nowN) {
				s.deepConfirmed.Store(hashConfirmed(s.hash))
			}
		}
		if prev := s.lastOff.Load(); prev > 0 {
			if b := gc(); b != nil && shouldInterruptForSeek(prev, off, b.ReadAheadBudget) {
				s.seekCount.Add(1)
				ttffStats.seekLatency.Add(d)
				jumped = true
			}
		} else if prev == 0 {
			// Previous data read was the header at offset 0 — a served read,
			// not an uninitialized offset (those are seeded -1 by ttffRegister,
			// and shouldInterruptForSeek ignores prevOff<=0). A jump beyond the
			// read-ahead budget from the header is a real seek.
			if b := gc(); b != nil && off > b.ReadAheadBudget {
				s.seekCount.Add(1)
				ttffStats.seekLatency.Add(d)
				jumped = true
			}
		}
		s.readRangeMu.Lock()
		s.lastEnd.Store(off + int64(n))
		s.lastOff.Store(off)
		s.readRangeMu.Unlock()
	}
	start := nowN - d.Nanoseconds()
	armed := s.seekArmedAt.Load()
	if jumped {
		armed = start
	}
	if d > ttffStallDuration && armed != 0 && start-armed <= int64(seekStallWindow) {
		cause = stallCauseSeek
	}
	if n > 0 && (src == srcRACacheHit || src == srcRollingHit) {
		armed = 0
	}
	if armed != s.seekArmedAt.Load() {
		s.seekArmedAt.Store(armed)
	}
	if d > ttffStallDuration {
		s.stallCount.Add(1)
		if cause == stallCauseSeek {
			s.seekStalls.Add(1)
		}
		ms := d.Milliseconds()
		s.activity.recordStall(nowN, ms, cause == stallCauseSeek)
		for {
			cur := s.maxStallMS.Load()
			if ms <= cur || s.maxStallMS.CompareAndSwap(cur, ms) {
				break
			}
		}
	}
	return cause
}

// ttffIsReal decides at close time whether a session was a real playback
// (vs a Plex/Samba scan probe). Scanners read almost nothing — even a tail
// Cues probe stays within one chunk (see tailProbeZoneSize docs in pump.go);
// any 1MB+ of data, or a tail/deep read of more than 64KB, is playback.
func ttffIsReal(tailOrDeep bool, bytesRead int64) bool {
	if bytesRead >= ttffProbeMinRead {
		return true
	}
	return tailOrDeep && bytesRead > ttffTailMinRead
}

// sessionActivePeers reports the connections a release currently has. A var so the
// verdict can be exercised without a live torrent.
var sessionActivePeers = native.ActivePeers

// reportSwarmVerdict turns one finished session into a verdict. It acquits on bytes
// that came from the swarm, and condemns a release when a whole session, however long its
// caller chose to keep it open, ended without a single byte served and with a read
// that gave up. The observation window is the session rather than one 8s fetch:
// that timeout exists to keep a FUSE read under the smbd D-state watchdog, and
// reading a swarm's health out of it was answering a question it was never asked.
//
// What it will not do is acquit on any byte served: a session fed entirely by the
// SSD warmup would clear the counter of a release the swarm never touched, which is
// how a half-dead title stays invisible. Only srcFetchBlock counts as an answer.
//
// Runs before the ttffIsReal filter below on purpose: a session that served nothing
// is exactly what that filter drops, and exactly what this needs to see.
//
// Returns true exactly when it logged the [DeadSwarm] line and condemned the release;
// /api/sessions reports that session as dead_swarm.
func (s *TTFFSession) reportSwarmVerdict() bool {
	if native.ReachabilityOutcome == nil || s.hash == "" {
		return false
	}
	// The swarm answered at some point in this session: that clears whatever the
	// counter had gathered, however the session ended afterwards. Without this the
	// count only ever grows, and a release broken for a day by a tracker outage is
	// reaped after it has already recovered.
	if s.servedByNet.Load() {
		native.ReachabilityOutcome(native.Outcome{Hash: s.hash, Kind: native.OutcomeSwarmRead})
		return false
	}
	// Deliberately not bytesRead: it counts what the player received, and the SSD
	// warmup feeds it too. A dead release left a 38-byte warmup file behind, served it
	// back on the next session, and suppressed its own condemnation with it. The same
	// measure decides both directions: only the swarm answers for a release.
	if !s.readFailed.Load() {
		return false
	}
	if opened := s.openedAt.Load(); opened == 0 ||
		time.Since(time.Unix(0, opened)) < sessionVerdictFloor {
		return false
	}
	logger.Info(fmt.Sprintf("[DeadSwarm] session of %s ended after %s with a failed read and nothing served", filepath.Base(s.path), time.Since(time.Unix(0, s.openedAt.Load())).Round(time.Second)), "file", filepath.Base(s.path))
	reason := failReasonUnknown
	if r := s.failReason.Load(); r != nil {
		reason = *r
	}
	native.ReachabilityOutcome(native.Outcome{
		Hash: s.hash, Kind: native.OutcomeFailed, Reason: reason, Source: failSourceMount,
	})
	return true
}

// closeSession records the session in the ring, writes its [Session] line, then
// aggregates it into the global histograms and logs one [TTFF] line (real
// playbacks only). Idempotent via closeOnce. Removes itself from the registry.
func (s *TTFFSession) closeSession() {
	s.closeSessionIf(false)
}

func (s *TTFFSession) closeSessionIf(probe bool) {
	plays.mu.Lock()
	detached := s.detachSessionLocked(probe)
	plays.mu.Unlock()
	if detached {
		s.reportClose()
	}
}

func (s *TTFFSession) reportClose() {
	s.closeOnce.Do(func() {
		finished := s.finishedPlay
		s.finishedPlay = nil
		s.expirePlayer(time.Now())
		s.resolveReaderBudget()
		dead := s.reportSwarmVerdict()
		// Before the ttffIsReal filter: probes and unserved sessions get a line too.
		rec := s.record(time.Now(), dead)
		countSessionClosed(rec.Outcome)
		closedSessions.add(rec)
		logSessionRecord(rec)
		real := ttffIsReal(s.tailOrDeep.Load(), s.bytesRead.Load())
		if finished != nil {
			finished.emit()
		}
		if !real {
			ttffStats.sessionsFiltered.Add(1)
			return
		}
		ttffStats.sessionsCompleted.Add(1)
		opened := s.openedAt.Load()
		if fd := s.firstDataAt.Load(); fd > 0 {
			ttffStats.openToHeader.Add(time.Duration(fd - opened))
		}
		if dr := s.firstDeepReadAt.Load(); dr > 0 {
			ttffStats.openToDeepRead.Add(time.Duration(dr - opened))
			i := confirmedIdx(s.deepConfirmed.Load())
			ttffStats.openToDeepReadBy[i].Add(time.Duration(dr - opened))
			ttffStats.deepReadBlocked[i].Add(time.Duration(s.blockedNS.Load()))
		}
		if sc := s.stallCount.Load(); sc > 0 {
			ttffStats.stallCount.Add(sc)
		}
		if ms := s.maxStallMS.Load(); ms > 0 {
			for {
				cur := ttffStats.maxStallMS.Load()
				if ms <= cur || ttffStats.maxStallMS.CompareAndSwap(cur, ms) {
					break
				}
			}
		}
		logger.Info(fmt.Sprintf("[TTFF] path=%s head=%d tail=%d header=%s deepread=%s seek=%d stalls=%d bytes=%d seek_stalls=%d", filepath.Base(s.path), boolToInt(s.warmupHeadReady.Load()), boolToInt(s.warmupTailReady.Load()), durOrDash(s.firstDataAt.Load(), opened), durOrDash(s.firstDeepReadAt.Load(), opened), s.seekCount.Load(), s.stallCount.Load(), s.bytesRead.Load(), s.seekStalls.Load()), "file", filepath.Base(s.path))
	})
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func durOrDash(t, opened int64) string {
	if t == 0 {
		return "-"
	}
	d := time.Duration(t - opened)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// --- Registry ---

var sessions sync.Map // path -> *TTFFSession

type ttffAgg struct {
	sessionsCompleted atomic.Int64
	sessionsFiltered  atomic.Int64
	openToHeader      TTFFHistogram
	openToDeepRead    TTFFHistogram
	seekLatency       TTFFHistogram
	warmupHead        TTFFHistogram
	warmupTail        TTFFHistogram
	raCacheHit        TTFFHistogram
	rollingHit        TTFFHistogram
	fetchBlock        TTFFHistogram
	stallCount        atomic.Int64
	maxStallMS        atomic.Int64
	// readBytes counts the inner reads before repair and final FUSE checks, per path
	// (indexed by ttffSource). Unlike the per-session byte fields it also counts reads
	// after a session closed and reads with no session, so it can exceed their sum.
	readBytes [srcFetchBlock + 1]atomic.Int64

	// openToDeepRead by confirmed (index 1 is confirmed), and the time the session's reads kept
	// the player waiting up to that read (TTFFSession.blockedNS).
	openToDeepReadBy [2]TTFFHistogram
	deepReadBlocked  [2]TTFFHistogram
}

var ttffStats ttffAgg

// ttffNow is the session clock; tests replace it.
var ttffNow = time.Now

// sessionOutcomes lists the outcomes a closed session can have, in the order the
// metrics print them. The open outcome never reaches a close.
var sessionOutcomes = [...]string{outcomeServed, outcomeProbe, outcomeUnserved, outcomeDeadSwarm}

var sessionsClosedByOutcome [len(sessionOutcomes)]atomic.Int64

func countSessionClosed(outcome string) {
	for i, o := range sessionOutcomes {
		if o == outcome {
			sessionsClosedByOutcome[i].Add(1)
			return
		}
	}
}

// ttffRegisterOpening opens or reopens the session for a path. Reopening refreshes
// lastReadAt and the warmup flags, but openedAt is refreshed only while the
// session has not served data yet (probe-then-player): refreshing it after the
// first read would produce a negative or distorted openToHeader (observed
// header=-75ms: a second Open mid-session refreshed openedAt past firstDataAt).
// Non-torrent files (hash=="") are skipped.
// A regular Open must keep the session alive until storeOpenHandle.
func ttffRegisterOpening(path string, size int64, hash string, fileIndex int, headReady, tailReady bool, source *readahead.Source, openID uint64) *TTFFSession {
	if hash == "" {
		return nil
	}
	ns := &TTFFSession{path: path, size: size, hash: hash, fileIndex: fileIndex, id: sessionSeq.Add(1), originOpenID: openID}
	ns.opening.Store(1)
	ns.warmupHeadReady.Store(headReady)
	ns.warmupTailReady.Store(tailReady)
	now := ttffNow()
	nowN := now.UnixNano()
	ns.play.timingOrigin = playTimingAt(now)
	ns.openedAt.Store(nowN)
	ns.lastReadAt.Store(nowN)
	ns.lastOff.Store(-1)
	s := publishSession(ns, source)
	if s != nil && s != ns {
		s.setPlayer(time.Now(), nil, "")
		s.readRangeMu.Lock()
		if s.firstDataAt.Load() == 0 {
			s.openedAt.Store(nowN)
			s.lastOff.Store(-1)
		}
		s.readRangeMu.Unlock()
		s.lastReadAt.Store(nowN)
		s.warmupHeadReady.Store(headReady)
		s.warmupTailReady.Store(tailReady)
	}
	return s
}

func (s *TTFFSession) handlePublished() {
	if s != nil {
		s.opening.Add(-1)
	}
}

// Lock in webhook order, only at Open and idle resume. If the owner
// changed while acquiring the locks, retry with its new identity.
// The caller unlocks plays.mu first, then the returned state if present.
func lockPlayPublication(path string) *PlaybackState {
	for {
		v, _ := app.playbackRegistry.Load(path)
		ps, _ := v.(*PlaybackState)
		if ps != nil {
			ps.mu.Lock()
		}
		plays.mu.Lock()
		if current, _ := app.playbackRegistry.Load(path); current == v {
			return ps
		}
		plays.mu.Unlock()
		if ps != nil {
			ps.mu.Unlock()
		}
	}
}

// A webhook either sees the published session or leaves the healthy flag for us.
func publishSession(ns *TTFFSession, source *readahead.Source) *TTFFSession {
	ps := lockPlayPublication(ns.path)
	// A replacement may open before the old removal finishes. Separate
	// both the active session and any idle play before publishing it.
	// Report only after releasing the play and playback locks.
	var old *TTFFSession
	var finished *playAcc
	defer func() {
		if old != nil {
			old.reportClose()
		}
		if finished != nil {
			finished.emit()
		}
	}()
	if ps != nil {
		defer ps.mu.Unlock()
	}
	defer plays.mu.Unlock()
	if ns.opening.Load() != 0 {
		// Bind can precede a replacement. Recheck under the publication
		// lock before this Open can displace the new owner.
		if source.Stale() {
			return nil
		}
		if ps != nil && ps.Hash != "" && ps.Hash != ns.hash {
			ps.removed.Store(true)
			app.playbackRegistry.CompareAndDelete(ns.path, ps)
			ps = nil
		}
		if v, ok := sessions.Load(ns.path); ok && v.(*TTFFSession).hash != ns.hash {
			old = v.(*TTFFSession)
			old.detachSessionLocked(false)
		}
		if a := plays.m[ns.path]; a != nil && a.hash != ns.hash {
			finished = takePlayLocked(ns.path)
		}
		lastClosed.Delete(ns.path)
	} else if ps != nil && ps.Hash != "" && ps.Hash != ns.hash {
		return nil // the paused handle belongs to a replaced file
	}
	if v, ok := sessions.Load(ns.path); ok {
		s := v.(*TTFFSession)
		if s.hash != ns.hash {
			return nil // a new Open won the race with a resume
		}
		s.opening.Add(ns.opening.Load())
		if ns.opening.Load() != 0 {
			s.sharedOpens.Store(true)
		}
		if ps != nil && ps.IsHealthy {
			s.confirmed.Store(true)
		}
		return s
	}
	ns.confirmed.Store(ps != nil && ps.IsHealthy)
	sessions.Store(ns.path, ns)
	return ns
}

// stageRead records one inner read and stages its bytes until the final
// FUSE result is known. A stall counts against the serving handle's role.
func stageRead(ctx context.Context, path string, src ttffSource, d time.Duration, n int, off int64, role int) {
	ttffReadParts(ctx, path, src, d, n, off, role, nil).stage(ctx)
}

// A non-nil disk marks a checked read and counts any window bytes
// outside the primary origin, which determines the latency histogram.
func ttffReadParts(ctx context.Context, path string, src ttffSource, d time.Duration, n int, off int64, role int, disk *warmup.CheckedOrigins) deliveryPart {
	return ttffReadSplit(ctx, path, src, d, n, off, role, disk, 0)
}

// One mixed read has one request range and one latency. Keep the extra
// RAM or window bytes separate from its primary serving path.
func ttffReadSplit(ctx context.Context, path string, src ttffSource, d time.Duration, n int, off int64, role int, disk *warmup.CheckedOrigins, ram int) deliveryPart {
	primary := n - ram
	if ram > 0 {
		ttffStats.readBytes[srcRACacheHit].Add(int64(ram))
	}
	if disk != nil {
		primary -= disk.Head + disk.Tail
		if disk.Head > 0 {
			ttffStats.readBytes[srcWarmupHead].Add(int64(disk.Head))
		}
		if disk.Tail > 0 {
			ttffStats.readBytes[srcWarmupTail].Add(int64(disk.Tail))
		}
	}
	if primary > 0 && int(src) < len(ttffStats.readBytes) {
		ttffStats.readBytes[src].Add(int64(primary))
	}
	switch src {
	case srcWarmupHead:
		ttffStats.warmupHead.Add(d)
	case srcWarmupTail:
		ttffStats.warmupTail.Add(d)
	case srcRACacheHit:
		ttffStats.raCacheHit.Add(d)
	case srcRollingHit:
		ttffStats.rollingHit.Add(d)
	case srcFetchBlock:
		ttffStats.fetchBlock.Add(d)
	}
	cause := stallCausePlayback
	// A live read can outlast the idle close. Resume it on this handle.
	s := sessionForRead(path)
	var replay *playReplay
	if s != nil {
		req, _ := ctx.Value(deliveryKey{}).(*deliveryRequest)
		s.noteReader(req)
		if replay = s.replay.Load(); replay != nil {
			if !replay.includes(req) {
				replay = nil
			}
		}
		cause = s.recordReadParts(src, d, n, off, disk, ram, replay)
	}
	if d > ttffStallDuration {
		if disk != nil || src == srcRollingHit {
			// Count the stall with unknown peer evidence. Supplying no
			// range avoids synchronous refetch and peer snapshots.
			n = 0
		}
		countStall(path, cause, role, off, n, d, s, replay)
	}
	return deliveryPart{session: s, src: src, n: primary}
}

// ttffReadFailed classifies an exhausted read. A FUSE deadline that interrupts
// a live zero-byte read records the timeout reason directly instead.
func ttffReadFailed(ctx context.Context, path string) {
	if s := sessionForRead(path); s != nil {
		s.recordReadFailure(ctx, classifyFailure(s.hash))
	}
}

func (s *TTFFSession) recordReadFailure(ctx context.Context, reason string) {
	s.notePlayFailure(ctx)
	s.failedReads.Add(1)
	// Publish the reason first so a concurrent close cannot see a failure with
	// no reason attached.
	s.failReason.Store(&reason)
	s.readFailed.Store(true)
}

// closedInfo is what a closed session leaves behind so a later read on a handle that
// is still open can continue it: the identity to link to and the file's facts.
type closedInfo struct {
	id                   uint64
	size                 int64
	hash                 string
	fileIndex            int
	headReady, tailReady bool
	playEnded            bool // a stop webhook ended the play this session belonged to
}

var (
	sessionSeq atomic.Uint64
	// lastClosed holds the newest closed session per path until a read resumes it, a
	// fresh Open replaces it, or a release closes the path's last handle. A path that
	// closes and is never touched again keeps one small entry.
	lastClosed sync.Map // path -> closedInfo
	resumeMu   sync.Mutex
)

// Keep timeout evidence with the original session. A cold open or a
// paused handle can lack one at entry. Resolve that case synchronously,
// never from a worker that may outlive the FUSE request.
func sessionForRequest(ctx context.Context, path string) *TTFFSession {
	d, _ := ctx.Value(deliveryKey{}).(*deliveryRequest)
	if d == nil {
		return sessionForRead(path)
	}
	// The foreground request resolves at most once, before dispatch. Pin
	// even an absent owner across repairs and the terminal timeout.
	if d.owner == nil && !d.ownerResolved {
		d.owner = sessionForRead(path)
		if d.owner != nil {
			d.owner.noteReader(d)
		}
		d.ownerResolved = true
	}
	if d.owner == nil || d.owner.closed.Load() {
		return nil
	}
	return d.owner
}

// sessionForRead returns the session a read on path belongs to. A session closes
// after 60s idle (30s past ttffMaxLife) or when a probe releases, while a handle may
// still be open: a paused playback. The first read after such a close opens a new
// session on the same handle, linked to the one that closed (resumed_from), so the
// pause is one session per stretch of reads and each verdict judges its own reads.
// Only a read gets here: a probe's release never opens one. resumeMu is taken only
// when no session exists, never on the hot path.
func sessionForRead(path string) *TTFFSession {
	if val, ok := sessions.Load(path); ok {
		return val.(*TTFFSession)
	}
	resumeMu.Lock()
	defer resumeMu.Unlock()
	if val, ok := sessions.Load(path); ok { // another read resumed it first
		return val.(*TTFFSession)
	}
	// Keep the paused identity visible to mapped webhooks until publication.
	// A replacement or another close may install its own record meanwhile.
	v, ok := lastClosed.Load(path)
	if !ok {
		return nil
	}
	ci := v.(closedInfo)
	ns := &TTFFSession{path: path, size: ci.size, hash: ci.hash, fileIndex: ci.fileIndex,
		id: sessionSeq.Add(1), resumedFrom: ci.id, afterPlayEnd: ci.playEnded}
	ns.warmupHeadReady.Store(ci.headReady)
	ns.warmupTailReady.Store(ci.tailReady)
	now := ttffNow()
	nowN := now.UnixNano()
	ns.play.timingOrigin = playTimingAt(now)
	ns.openedAt.Store(nowN)
	ns.lastReadAt.Store(nowN)
	ns.lastOff.Store(-1)
	s := publishSession(ns, nil)
	lastClosed.CompareAndDelete(path, v)
	return s
}

// A slotless probe can close immediately. Check its siblings under the
// same lock as session publication, before discarding the resume record.
func ttffReleaseClose(path string) {
	if val, ok := sessions.Load(path); ok {
		if s := val.(*TTFFSession); s.bytesRead.Load() == 0 {
			s.closeSessionIf(true)
		}
	}
}

// closeAllSessions closes every open session through the normal close path, so each
// gets its verdict, counters and [Session] line once (closeOnce) and the usual rules
// apply: a session younger than sessionVerdictFloor is never condemned just because
// we stopped. Runs synchronously inside the shutdown deadline, before state is saved.
func closeAllSessions() {
	n := 0
	sessions.Range(func(_, val any) bool {
		val.(*TTFFSession).closeSession()
		n++
		return true
	})
	if n > 0 {
		logger.Info(fmt.Sprintf("[Sessions] closed %d open session(s) at shutdown", n), "n", n)
	}
	finishAllPlays()
}

// Test-only overrides of the session idle close and the cleanup tick, read once at
// start. They exist so the end-to-end variants that wait for a session to close do not
// wait minutes; they are not configuration.
const (
	envTestSessionIdleClose = "FLODNI_TEST_SESSION_IDLE_CLOSE"
	envTestSessionTick      = "FLODNI_TEST_SESSION_TICK"
	ttffTestMin             = time.Second
	ttffTestMax             = 10 * time.Minute
	ttffDefaultTick         = 60 * time.Second
)

// ttffTiming returns the idle close and the cleanup tick: the defaults, or the
// test-only environment values when they parse as Go durations within 1s..10m. A value
// outside that is ignored. notes says what was applied or ignored, for one log line each.
func ttffTiming(getenv func(string) string) (idle, tick time.Duration, notes []string) {
	idle, tick = ttffIdleClose, ttffDefaultTick
	for _, o := range []struct {
		name string
		dst  *time.Duration
	}{{envTestSessionIdleClose, &idle}, {envTestSessionTick, &tick}} {
		raw := getenv(o.name)
		if raw == "" {
			continue
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < ttffTestMin || d > ttffTestMax {
			notes = append(notes, fmt.Sprintf("%s=%q ignored: want a duration from %s to %s", o.name, raw, ttffTestMin, ttffTestMax))
			continue
		}
		*o.dst = d
		notes = append(notes, fmt.Sprintf("%s=%s (test only)", o.name, d))
	}
	return idle, tick, notes
}

// ttffCleanupLoop closes sessions idle for the idle close (ttffIdleClose unless a test
// overrides it), or idle beyond 30s once older than ttffMaxLife (zombie handles with
// periodic probe reads); active playbacks are never closed by age.
func ttffCleanupLoop() {
	idleClose, tickEvery, notes := ttffTiming(os.Getenv)
	for _, n := range notes {
		logger.Info(fmt.Sprintf("[Sessions] %s", n), "n", n)
	}
	ticker := time.NewTicker(tickEvery)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		nowN := now.UnixNano()
		sessions.Range(func(key, val interface{}) bool {
			s := val.(*TTFFSession)
			s.expirePlayer(now)
			if s.idleAt(nowN, idleClose) {
				s.closeIdleSession(nowN, idleClose)
			}
			return true
		})
	}
}

func (s *TTFFSession) idleAt(nowN int64, idleClose time.Duration) bool {
	idle := nowN - s.lastReadAt.Load()
	return idle > int64(idleClose) ||
		(idle > int64(30*time.Second) && nowN-s.openedAt.Load() > int64(ttffMaxLife))
}

// An Open can refresh the session after the sweep selected it. Let
// publication finish even when the Open itself outlasts the idle window.
func (s *TTFFSession) closeIdleSession(nowN int64, idleClose time.Duration) {
	plays.mu.Lock()
	detached := s.opening.Load() == 0 && s.idleAt(nowN, idleClose) && s.detachSessionLocked(false)
	plays.mu.Unlock()
	if detached {
		s.reportClose()
	}
}

// histJSON renders a histogram as JSON for /metrics/ttff.
func histJSON(h *TTFFHistogram) string {
	return fmt.Sprintf(`{"avg":%.0f,"p50":%.0f,"p95":%.0f,"p99":%.0f,"max":%.0f,"count":%d}`,
		h.Avg(), h.Pct(0.50), h.Pct(0.95), h.Pct(0.99), h.Max(), h.Count())
}
