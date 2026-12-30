package daemon

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/warmup"
)

// A play joins confirmed sessions on a path across pauses. Every confirmed
// session contributes to the outcome. Only sessions passing ttffIsReal enter
// the existing [Play] line, stall counters and first-byte histogram.
//
// A stop snapshots the open session. Closing the session folds it before
// removing it from the registry, so a concurrent stop cannot miss it. The
// natural end is a close without an open handle. Shutdown flushes the rest.

// playAcc is the sum of a play's sessions so far.
type playAcc struct {
	summary    playSummary
	hash, path string
	sessions   int
	resumed    bool  // a merged session continued an earlier one of the same play
	startMS    int64 // first session's open to first byte; -1 when it never got one
	playTotals
}

type playTotals struct {
	watchNS      int64
	stalledNS    int64
	byOrigin     [numStallOrigins]int64
	byRole       [numStallRoles]int64
	byVerdict    [numStallVerdicts]int64
	bySlots      [numStallSlots]int64
	peerSums     [numStallKinds]int64
	idle         int64
	bytesFetch   int64
	bytesRA      int64
	bytesRolling int64
	bytesHead    int64
	bytesTail    int64
}

func (a *playAcc) stalls() int64 {
	var n int64
	for _, c := range a.byOrigin {
		n += c
	}
	return n
}

// plays is the table of plays in progress, by path. Its lock is taken at a session
// close, a stop, a last release and shutdown, never on a read.
var plays struct {
	mu sync.Mutex
	m  map[string]*playAcc
}

var playStats struct {
	outcomes                                 [len(playOutcomeNames)]atomic.Int64
	failedReads, deepFailures, cacheFailures atomic.Int64
	firstSwarm                               TTFFHistogram
	byStalled                                [2]atomic.Int64 // index 1: the play had at least one stall
	start                                    TTFFHistogram
}

// The session accumulates every read. A replay accumulates only requests
// started in its interval, including raw bytes later discarded on error.
type playCounters struct {
	play      playReads
	delivered torrentDelivery // only bytes in successful FUSE replies
	// Bytes from inner reads per serving path, for /api/sessions and the
	// [Session] line. A later repair or final deadline can discard them.
	bytesFetchBlock atomic.Int64
	bytesRACacheHit atomic.Int64
	bytesRollingHit atomic.Int64
	bytesWarmupHead atomic.Int64
	bytesWarmupTail atomic.Int64
	watchNS         atomic.Int64
	stalledNS       atomic.Int64
	stallByOrigin   [numStallOrigins]atomic.Int64
	stallByRole     [numStallRoles]atomic.Int64
	// stallByVerdict and stallBySlots: the same stalls by what the engine's peers looked like.
	stallByVerdict [numStallVerdicts]atomic.Int64
	stallBySlots   [numStallSlots]atomic.Int64
	// stallPeerSums and stallWillingIdle: the engine's peer counts summed over the stalls it
	// could answer for, and the stalls with willing peers and no delivery.
	stallPeerSums    [numStallKinds]atomic.Int64
	stallWillingIdle atomic.Int64
}

func (s *playCounters) countRawBytes(src ttffSource, n int, disk *warmup.CheckedOrigins, ram int) {
	primary := int64(n - ram)
	if ram > 0 {
		s.bytesRACacheHit.Add(int64(ram))
	}
	if disk != nil {
		primary -= int64(disk.Head + disk.Tail)
		if disk.Head > 0 {
			s.bytesWarmupHead.Add(int64(disk.Head))
		}
		if disk.Tail > 0 {
			s.bytesWarmupTail.Add(int64(disk.Tail))
		}
	}
	switch src {
	case srcWarmupHead:
		s.bytesWarmupHead.Add(primary)
	case srcWarmupTail:
		s.bytesWarmupTail.Add(primary)
	case srcRACacheHit:
		s.bytesRACacheHit.Add(primary)
	case srcRollingHit:
		s.bytesRollingHit.Add(primary)
	case srcFetchBlock:
		s.bytesFetchBlock.Add(primary)
	}
}

// A confirmed replay can reuse an open session. Keep session, budget and
// verdict counters cumulative, but start a new interval for the play only.
type playReplay struct {
	playCounters
	openedAt    int64
	firstDataAt atomic.Int64
	deep        atomic.Bool
}

// A subtitle projection or timeout worker can finish after a new play starts.
func (r *playReplay) includes(d *deliveryRequest) bool {
	return d == nil || d.startedAt >= r.openedAt
}

// Caller holds PlaybackState.mu. Publish the session confirmation before
// the healthy state can be observed, including while a handoff is pending.
func confirmPlay(path, hash string, started bool) {
	plays.mu.Lock()
	defer plays.mu.Unlock()
	v, ok := sessions.Load(path)
	if !ok {
		return
	}
	s := v.(*TTFFSession)
	if hash != "" && hash != s.hash {
		return
	}
	s.confirmed.Store(true)
	if !started || !s.playStopped.Load() {
		return
	}
	now := ttffNow()
	replay := &playReplay{openedAt: now.UnixNano()}
	replay.play.timingOrigin = playTimingAt(now)
	s.replay.Store(replay)
	s.playReported.Store(false)
	s.playStopped.Store(false)
}

// Caller holds plays.mu through the fold and any removal from the table.
func (s *TTFFSession) playMergeLocked() {
	if !s.confirmed.Load() || !s.playReported.CompareAndSwap(false, true) {
		return
	}
	if plays.m == nil {
		plays.m = make(map[string]*playAcc)
	}
	a := plays.m[s.path]
	if a == nil {
		a = &playAcc{hash: s.hash, path: s.path, startMS: -1}
		plays.m[s.path] = a
	}
	a.summary.merge(s)
	fd, opened := s.firstDataAt.Load(), s.openedAt.Load()
	deep, n := s.tailOrDeep.Load(), s.bytesRead.Load()
	counters := &s.playCounters
	replay := s.replay.Load()
	if replay != nil {
		fd, opened = replay.firstDataAt.Load(), replay.openedAt
		counters = &replay.playCounters
		deep = replay.deep.Load()
		n = counters.bytesFetchBlock.Load() + counters.bytesRACacheHit.Load() + counters.bytesRollingHit.Load() +
			counters.bytesWarmupHead.Load() + counters.bytesWarmupTail.Load()
	}
	if !ttffIsReal(deep, n) {
		return
	}
	if a.sessions == 0 {
		a.hash = s.hash
		if fd > 0 {
			a.startMS = max(time.Duration(fd-opened).Milliseconds(), 0)
		}
	}
	a.sessions++
	if replay == nil && s.resumedFrom != 0 && !s.afterPlayEnd {
		a.resumed = true
	}
	a.addSession(counters)
}

func (a *playTotals) addSession(s *playCounters) {
	a.watchNS += s.watchNS.Load()
	a.stalledNS += s.stalledNS.Load()
	for i := range a.byOrigin {
		a.byOrigin[i] += s.stallByOrigin[i].Load()
	}
	for i := range a.byRole {
		a.byRole[i] += s.stallByRole[i].Load()
	}
	for i := range a.byVerdict {
		a.byVerdict[i] += s.stallByVerdict[i].Load()
	}
	for i := range a.bySlots {
		a.bySlots[i] += s.stallBySlots[i].Load()
	}
	for i := range a.peerSums {
		a.peerSums[i] += s.stallPeerSums[i].Load()
	}
	a.idle += s.stallWillingIdle.Load()
	a.bytesFetch += s.bytesFetchBlock.Load()
	a.bytesRA += s.bytesRACacheHit.Load()
	a.bytesRolling += s.bytesRollingHit.Load()
	a.bytesHead += s.bytesWarmupHead.Load()
	a.bytesTail += s.bytesWarmupTail.Load()
}

// The open tracker counts pump references. A handle reading on demand
// may never take one. Release sets its latch before ttffReleaseClose and
// removes the handle from the registry later, in releaseResources.
func livePlayReader(path, hash string) bool {
	return anyLiveHandleMatching(path, func(h *MkvHandle) bool {
		return !h.released.Load() && (h.openHash == "" || h.openHash == hash)
	})
}

// Detach and fold together, before potentially slow verdict or logging work.
// Nothing below consults the engine or takes resumeMu under the play lock.
func (s *TTFFSession) detachSessionLocked(probe bool) bool {
	if s.closed.Load() {
		return true // join the same closeOnce, even if its verdict is pending
	}
	// Registration increments opening under this lock. Once it drops the
	// count the handle is visible, even without a pump or a webhook.
	live := (probe || s.confirmed.Load()) && (s.opening.Load() != 0 ||
		globalOpenTracker.IsPathOpen(s.path) || livePlayReader(s.path, s.hash))
	if probe && (s.bytesRead.Load() != 0 || live) {
		return false
	}
	s.closed.Store(true)
	s.playMergeLocked()
	if s.confirmed.Load() && !live {
		s.finishedPlay = takePlayLocked(s.path)
	}
	if sessions.CompareAndDelete(s.path, s) {
		if probe {
			lastClosed.Delete(s.path)
		} else {
			lastClosed.Store(s.path, closedInfo{id: s.id, size: s.size, hash: s.hash,
				fileIndex: s.fileIndex, headReady: s.warmupHeadReady.Load(), tailReady: s.warmupTailReady.Load(),
				playEnded: s.playStopped.Load() || s.finishedPlay != nil})
		}
	}
	return true
}

// A removed stub cannot resume, even when a retired handle still owns
// a pump reference. Detach the session and collect any idle play before
// verdicts or logging can let a replacement reuse the path. Lock in the
// same order as sessionForRead and publishSession.
func finishRemovedPlay(path string, removed *PlaybackState) {
	resumeMu.Lock()
	if removed != nil {
		removed.mu.Lock()
	}
	plays.mu.Lock()
	if removed != nil {
		removed.removed.Store(true)
		app.playbackRegistry.CompareAndDelete(path, removed)
	}
	// A cold open can already have replaced the playback entry while
	// force-close waited for readers. Never detach its session or play.
	current, _ := app.playbackRegistry.Load(path)
	next, _ := current.(*PlaybackState)
	owns := func(hash string) bool {
		if next != nil && (removed == nil || hash == next.Hash) {
			return false
		}
		return removed == nil || removed.Hash == "" || hash == removed.Hash
	}
	var s *TTFFSession
	if v, ok := sessions.Load(path); ok && owns(v.(*TTFFSession).hash) {
		s = v.(*TTFFSession)
		s.detachSessionLocked(false)
	}
	var a *playAcc
	if pending := plays.m[path]; pending != nil && owns(pending.hash) {
		a = takePlayLocked(path)
	}
	if v, ok := lastClosed.Load(path); ok && owns(v.(closedInfo).hash) {
		lastClosed.Delete(path)
	}
	plays.mu.Unlock()
	if removed != nil {
		removed.mu.Unlock()
	}
	resumeMu.Unlock()

	if removed != nil {
		invalidateConfirmed()
		forgetRemovedPlayback(path, removed.Hash)
	}
	if s != nil {
		s.reportClose()
	}
	if a != nil {
		a.emit()
	}
}

// A release during an open session can be a seek. Only an already closed
// session with no remaining handles can finish here.
func (h *MkvHandle) finishIdlePlay() {
	if h.ram.Stale() {
		return
	}
	hash := h.openHash // also available on an unresolved cold handle
	if hash == "" {
		h.mu.Lock()
		hash = h.hash
		h.mu.Unlock()
	}
	plays.mu.Lock()
	a := plays.m[h.path]
	_, active := sessions.Load(h.path)
	if a == nil || a.hash != hash || active || globalOpenTracker.IsPathOpen(h.path) || livePlayReader(h.path, hash) {
		plays.mu.Unlock()
		return
	}
	a = takePlayLocked(h.path)
	plays.mu.Unlock()
	markPlayEnded(h.path, a.hash)
	a.emit()
}

// noteStall adds one stall to the session's own tallies (countStall calls it).
func (s *playCounters) noteStall(origin, role int, ev stallPeerEvidence, d time.Duration) {
	s.stallByOrigin[origin].Add(1)
	s.stallByRole[role].Add(1)
	s.stallByVerdict[ev.verdict].Add(1)
	s.stallBySlots[ev.slots].Add(1)
	if ev.ok {
		for kind, v := range ev.counts() {
			s.stallPeerSums[kind].Add(v)
		}
	}
	if ev.willingIdle() {
		s.stallWillingIdle.Add(1)
	}
	s.stalledNS.Add(max(d.Nanoseconds(), 0))
}

// A stop and its snapshot are one transition, using the same lock order
// as confirmation. A later replay can start while this stop is logging.
func (ps *PlaybackState) stopWebhook(path string, warming ...*nextWarmEvent) time.Time {
	return ps.stopViewerWebhook(path, time.Now(), 0, warming...)
}

func (ps *PlaybackState) stopViewerWebhook(path string, received time.Time, viewer uint64, warming ...*nextWarmEvent) time.Time {
	return ps.stopMatchedViewer(path, received, viewer, nil, warming...)
}

func (ps *PlaybackState) stopMatchedViewer(path string, received time.Time, viewer uint64, episode *earlyPlexTarget, warming ...*nextWarmEvent) time.Time {
	offsets, newestReader := playbackReaders(path)
	ps.mu.Lock()
	anonymous := episode != nil && viewer == 0
	if ps.superseded() || episode != nil && !episode.ownsLocked(ps, true) {
		ps.mu.Unlock()
		return time.Time{}
	}
	newerAnonymous := episode != nil && ps.mappedAnonymousStart.After(received)
	if anonymous && newerAnonymous {
		// A delayed departure can still account for an earlier viewer,
		// but cannot spend a play or resume received after the stop.
		if ps.viewers.active(received) > 0 {
			ps.viewers.anonymousStop(received)
			ps.viewers.markDeparture(received, newestReader)
			multiViewerStopsPreserved.Add(1)
		}
		ps.mu.Unlock()
		return time.Time{}
	}
	// Account for a named departure even when a newer anonymous mapped
	// resume independently keeps the file playing.
	if ps.IsHealthy && (ps.viewers.preserve(viewer, received, len(offsets) > 1, newestReader) || newerAnonymous) {
		ps.viewers.rememberStop(viewer, received)
		ps.mu.Unlock()
		multiViewerStopsPreserved.Add(1)
		return time.Time{}
	}
	if anonymous && received.After(ps.mappedAnonymousStop) {
		ps.mappedAnonymousStop = received
	}
	plays.mu.Lock()
	ps.IsStopped = true
	ps.setHealthyLocked(false)
	ps.viewers.rememberStop(viewer, received)
	ps.redialAfter, ps.redialGeneration = ps.ConfirmedAt, 0
	stoppedAt := ps.ConfirmedAt
	if v, ok := sessions.Load(path); ok {
		s := v.(*TTFFSession)
		if s.confirmed.Load() && (ps.Hash == "" || ps.Hash == s.hash) {
			s.playStopped.Store(true)
			s.playMergeLocked()
		}
	}
	var a *playAcc
	if pending := plays.m[path]; pending != nil && (ps.Hash == "" || ps.Hash == pending.hash) {
		a = takePlayLocked(path)
	}
	plays.mu.Unlock()
	var finish func()
	if len(warming) != 0 && warming[0] != nil {
		finish = warming[0].stopLocked(ps)
	}
	ps.mu.Unlock()
	if finish != nil {
		finish()
	}
	if a != nil {
		markPlayEnded(path, a.hash)
		a.emit()
	}
	return stoppedAt
}

// An external unmount bypasses the signal shutdown sequence. Fold any
// outstanding confirmations without triggering new session verdicts,
// changing playback holds or waiting on the writer under the play lock.
func (h *playbackHistory) closeAfterUnmount() {
	plays.mu.Lock()
	sessions.Range(func(_, value any) bool {
		value.(*TTFFSession).playMergeLocked()
		return true
	})
	takeAllPlaysLocked()
	plays.mu.Unlock()
	h.close()
}

// Capture the anonymous result at the ownership transfer, before a verdict
// or log can block and leave shutdown unable to find the play. record only
// updates bounded memory and signals the writer. It never waits for disk.
func (a *playAcc) recordHistoryLocked() {
	processPlaybackHistory.Load().record(playHistoryEvent{
		outcome: playOutcomeNames[a.summary.outcome()], failures: a.summary.failures,
		timing:   a.summary.failureTiming(),
		eligible: a.sessions > 0, stalls: a.stalls(), stallMS: time.Duration(a.stalledNS).Milliseconds(),
	})
}

func takePlayLocked(path string) *playAcc {
	a := plays.m[path]
	if a != nil {
		a.recordHistoryLocked()
		delete(plays.m, path)
	}
	return a
}

func takeAllPlaysLocked() map[string]*playAcc {
	pending := plays.m
	for _, a := range pending {
		a.recordHistoryLocked()
	}
	plays.m = nil
	return pending
}

// markPlayEnded flags the path's last closed session as the end of a play, if a read
// has not resumed it yet, so the next session on the path starts a new play.
func markPlayEnded(path, hash string) {
	resumeMu.Lock()
	defer resumeMu.Unlock()
	if v, ok := lastClosed.Load(path); ok && v.(closedInfo).hash == hash {
		ci := v.(closedInfo)
		ci.playEnded = true
		lastClosed.CompareAndSwap(path, v, ci)
	}
}

// finishAllPlays ends every play in progress at shutdown, after the sessions are closed.
func finishAllPlays() {
	plays.mu.Lock()
	pending := takeAllPlaysLocked()
	plays.mu.Unlock()
	for path, a := range pending {
		markPlayEnded(path, a.hash)
		a.emit()
	}
}

// emit counts the play and writes its [Play] line.
func (a *playAcc) emit() {
	a.summary.count()
	if a.sessions == 0 {
		return
	}
	stalls := a.stalls()
	playStats.byStalled[confirmedIdx(stalls > 0)].Add(1)
	if a.startMS >= 0 {
		playStats.start.Add(time.Duration(a.startMS) * time.Millisecond)
	}
	short := a.hash
	if len(short) > 8 {
		short = short[:8]
	}
	file := filepath.Base(a.path)
	logger.Info("[Play]",
		"hash", short,
		"file", file,
		"start_ms", a.startMS,
		"watch_s", roundSeconds(a.watchNS),
		"stalls", stalls,
		"stalls_evicted", a.byOrigin[stallOriginEvicted],
		"stalls_pump_behind", a.byOrigin[stallOriginPumpBehind],
		"stalls_no_pump", a.byOrigin[stallOriginNoPump],
		"stalls_swarm", a.byOrigin[stallOriginSwarm],
		"stalls_primary", a.byRole[stallRolePrimary],
		"stalls_second", a.byRole[stallRoleSecond],
		"stalls_peers_none", a.byVerdict[stallVerdictNone],
		"stalls_peers_choking", a.byVerdict[stallVerdictChoking],
		"stalls_peers_one", a.byVerdict[stallVerdictOne],
		"stalls_peers_several", a.byVerdict[stallVerdictSeveral],
		"stalls_peers_unknown", a.byVerdict[stallVerdictUnknown],
		"stalls_slots_full", a.bySlots[stallSlotsFull],
		"stalls_willing_idle", a.idle,
		"stall_peers_connected", a.peerSums[stallKindConnected],
		"stall_peers_have", a.peerSums[stallKindHave],
		"stall_peers_willing", a.peerSums[stallKindWilling],
		"stall_peers_choking_long", a.peerSums[stallKindChokingLong],
		"stall_peers_delivered", a.peerSums[stallKindDelivered],
		"stalled_s", roundSeconds(a.stalledNS),
		"sessions", a.sessions,
		"resumed", a.resumed,
		"bytes_fetch_block", a.bytesFetch,
		"bytes_racache_hit", a.bytesRA,
		"bytes_rolling_hit", a.bytesRolling,
		"bytes_warmup_head", a.bytesHead,
		"bytes_warmup_tail", a.bytesTail,
	)
}

// roundSeconds is ns in seconds to one decimal.
func roundSeconds(ns int64) float64 {
	return float64(ns/int64(100*time.Millisecond)) / 10
}
