package daemon

import (
	"context"
	"errors"
	"flodni/internal/flog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/library"
	"flodni/internal/promtext"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

// Next episode (roadmap step 23, built, opt-in, off by default): while an episode
// plays, confirmed by the media server, the windows of the episode after it are filled
// so a binge starts at once. It goes through warm on add's warmer (so it needs
// warm_on_add and warmup_dir), looks the next episode up in the library by season and
// episode within the same show, and never evicts. At most one fill is in flight per
// show. An episode of the torrent being played (a season pack) is skipped unless
// warm_next_episode_same_torrent is set: a second reader on the playing torrent
// splits the engine's read-ahead.

// Outcomes of flodni_warm_next_episode_total, one per confirmed play of a library
// episode while warm_next_episode is on.
const (
	nextQueued      = "queued"       // the fill of the next episode was handed to the warmer
	nextNone        = "no_next"      // the library has no next episode of the show
	nextSameTorrent = "same_torrent" // the next episode is in the playing torrent and that is not allowed
	nextNoRoom      = "no_room"      // the cache has no room without evicting
	nextAlreadyWarm = "already_warm" // both windows are on disk already
	nextInFlight    = "in_flight"    // a fill for this show is still running
	nextStopped     = "stopped"      // last source retired before queue admission
	nextError       = "error"        // the library could not be listed, or the cache cannot be asked
)

var nextOutcomes = []string{nextQueued, nextNone, nextSameTorrent, nextNoRoom, nextAlreadyWarm, nextInFlight, nextStopped, nextError}

// nextEpisodeWarm is the decision. Everything it touches is a field, so a test needs no
// engine, library or cache.
type nextEpisodeWarm struct {
	// on reports warm_next_episode (with warm on add active) and the same-torrent switch.
	on   func() (enabled, sameTorrent bool)
	list func() ([]library.Item, error)
	// room asks the cache, fetching and evicting nothing: whether both windows are warm
	// already, or ErrNoRoom when the windows would not fit.
	room        func(k warmup.FileKey, size int64) (alreadyWarm bool, err error)
	add         func(hash string, f warmer.File, ticket *warmer.NextTicket, done func(), guards ...context.Context) bool
	logf        func(format string, v ...interface{})
	warmContext func(hash string) context.Context
	policySkip  func()
	discard     func()
	withdrawn   atomic.Int64

	mu       sync.Mutex
	inflight map[string]*nextRequest // by show directory
	counts   map[string]*atomic.Int64
}

func newNextEpisodeWarm() *nextEpisodeWarm {
	n := &nextEpisodeWarm{inflight: map[string]*nextRequest{}, counts: map[string]*atomic.Int64{}}
	for _, o := range nextOutcomes {
		n.counts[o] = new(atomic.Int64)
	}
	return n
}

// warmNext is the process-wide instance, nil until the library is up (a build or test
// that never created it ignores confirmed plays).
var warmNext *nextEpisodeWarm

var warnWarmNextNoWarmOnAdd sync.Once

// warmNextEnabled is the switch: warm_next_episode on, and the machinery it needs,
// which is warm on add's (warm_on_add and warmup_dir).
func warmNextEnabled() (enabled, sameTorrent bool) {
	c := gc()
	if c == nil || !c.WarmNextEpisode || warmPolicyUnavailable.Load() {
		return false, false
	}
	if !warmOnAddActive() {
		warnWarmNextNoWarmOnAdd.Do(func() {
			logger.Warn("WARNING: warm_next_episode is set but warm_on_add and warmup_dir are not both set: the next episode is not warmed")
		})
		return false, false
	}
	return true, c.WarmNextEpisodeSameTorrent
}

// startWarmNext wires the process-wide instance to the library, the cache and the warmer.
func startWarmNext(m *library.Manager) {
	n := newNextEpisodeWarm()
	n.on = warmNextEnabled
	n.list = func() ([]library.Item, error) { return m.List("tv") }
	n.room = func(k warmup.FileKey, size int64) (bool, error) {
		if err := checkStubSize(k, size); err != nil {
			return false, err
		}
		res, err := warmup.DiskWarmup.FillWindows(warmup.FillRequest{
			Key: k, FileSize: size, Policy: warmup.EvictNone, Trigger: warmer.TriggerNext,
			RoomOnly: true})
		return res.AlreadyWarm, err
	}
	n.add = addWarmer.AddNextGuarded
	n.discard = addWarmer.DiscardWithdrawnNext
	n.warmContext = backgroundWarmContext
	n.policySkip = func() { countWarmPolicySkip(warmer.TriggerNext, 1) }
	n.logf = flog.Logf(logger)
	warmNext = n
}

// showDir is the directory of a show: the stubs are TVDir/<show>/Season.NN/<file>.
func showDir(it library.Item) string { return filepath.Dir(filepath.Dir(it.Path)) }

// nextOf finds the stub after (season, episode) in the show: the next episode of the
// season, else the first of the next season. The newest stub wins when a release was
// replaced. A stub with no hash, index or size cannot be filled.
func nextOf(items []library.Item, show string, season, episode int) (library.Item, bool) {
	var best library.Item
	found := false
	pick := func(s, e int) {
		for _, it := range items {
			if showDir(it) != show || it.Season != s || it.Episode != e ||
				it.Hash == "" || it.FileIndex <= 0 || it.Size <= 0 {
				continue
			}
			if !found || it.ModTime.After(best.ModTime) {
				best, found = it, true
			}
		}
	}
	pick(season, episode+1)
	if !found {
		pick(season+1, 1)
	}
	return best, found
}

func (n *nextEpisodeWarm) contextFor(hash string) context.Context {
	if n.warmContext == nil {
		return nil
	}
	return n.warmContext(strings.ToLower(hash))
}

func (n *nextEpisodeWarm) skipPolicy(guards ...context.Context) {
	for _, guard := range guards {
		if n.policySkip != nil && warmup.PolicyCancelled(guard) {
			n.policySkip()
			return
		}
	}
}

// A single precise stop can retire only the generation that owned this
// file. Multiple live handles might be independent viewers.
func multipleNextHandles(path string) bool {
	seen := 0
	return anyLiveHandleMatching(path, func(*MkvHandle) bool {
		seen++
		return seen > 1
	})
}

// Gather configuration and handle evidence before any playback locks.
// The webhook carries its own result through handoff and persistence.
type nextWarmEvent struct {
	n        *nextEpisodeWarm
	received time.Time
	multiple bool
	owner    *nextInterest
}

func (n *nextEpisodeWarm) event(path string, received time.Time) *nextWarmEvent {
	if n == nil {
		return nil
	}
	if enabled, _ := n.on(); !enabled {
		return nil
	}
	return &nextWarmEvent{n: n, received: received, multiple: multipleNextHandles(path)}
}

// Called with ps.mu held, after releasing plays.mu. The warming lock
// never nests playback locks and no callbacks run under either lock.
func (ev *nextWarmEvent) confirmLocked(ps *PlaybackState, started, play bool) {
	ev.n.mu.Lock()
	defer ev.n.mu.Unlock()
	ev.owner = ps.nextWarm.confirm(ev.received, started, play)
	if ev.multiple && ev.owner != nil {
		ev.owner.shared = true
	}
}

func (n *nextEpisodeWarm) stopEvent(path string, entries []exactMatchEntry, received time.Time) *nextWarmEvent {
	for _, e := range entries {
		if e.path != path && filepath.Base(e.path) == filepath.Base(path) {
			return nil
		}
	}
	return n.event(path, received)
}

func (ev *nextWarmEvent) stopLocked(ps *PlaybackState) func() {
	if ps.OpenedAt.After(ev.received) || ps.SessionStart.After(ev.received) {
		return nil
	}
	if current, _ := app.playbackRegistry.Load(ps.Path); current != ps || ps.removed.Load() {
		return nil
	}
	return ev.n.retire(&ps.nextWarm, ev.received, ev.multiple)
}

// At most one alternate is retained for a play arriving just before the
// prior episode's stop. No slot or cache space is reserved for it.
type nextRequest struct {
	show                   string
	key                    warmup.FileKey
	size                   int64
	same                   bool
	sourceGuard, destGuard context.Context
	ticket                 *warmer.NextTicket
	holds                  nextHolds
	alternate              *nextRequest
}

// Retire synchronously with the stop, but sweep and promote only once
// the caller has released the playback lock.
func (n *nextEpisodeWarm) retire(src *nextSource, received time.Time, multiple bool) func() {
	n.mu.Lock()
	defer n.mu.Unlock()
	h := src.stop(received, multiple)
	if h == nil {
		return nil
	}
	r := n.inflight[h.show]
	if r == nil {
		return nil
	}
	if alt := r.alternate; alt != nil && alt.holds.drop(h) {
		r.alternate = nil
	}
	if !r.holds.drop(h) || !r.ticket.Withdraw() {
		return nil
	}
	delete(n.inflight, r.show)
	alt := r.alternate
	r.alternate = nil
	if alt != nil {
		n.inflight[r.show] = alt
	}
	return func() {
		if n.discard != nil {
			n.discard()
		}
		if alt != nil {
			// Its play already counted in_flight. Recheck the original
			// guards and cache room off the webhook goroutine.
			go n.queue(alt)
		}
	}
}

// plan runs off the webhook goroutine. Movies and disabled warming count nothing.
func (n *nextEpisodeWarm) plan(k warmup.FileKey, owner *nextInterest) {
	enabled, sameTorrent := n.on()
	if !enabled {
		return
	}
	sourceGuard := n.contextFor(k.Hash)
	if warmContextBlocked(sourceGuard) {
		n.skipPolicy(sourceGuard)
		return
	}
	items, err := n.list()
	if warmContextBlocked(sourceGuard) {
		n.skipPolicy(sourceGuard)
		return
	}
	if err != nil {
		n.count(nextError)
		n.logf("WARNING: [WarmNext] cannot list the library: %v", err)
		return
	}
	var cur library.Item
	found := false
	for _, it := range items {
		if strings.EqualFold(it.Hash, k.Hash) && it.FileIndex == k.FileIdx && it.Season > 0 && it.Episode > 0 {
			cur, found = it, true
			break
		}
	}
	if !found {
		return
	}
	show := showDir(cur)
	next, ok := nextOf(items, show, cur.Season, cur.Episode)
	if !ok {
		n.count(nextNone)
		return
	}
	destGuard := n.contextFor(next.Hash)
	if warmContextBlocked(sourceGuard) || warmContextBlocked(destGuard) {
		n.skipPolicy(sourceGuard, destGuard)
		return
	}
	same := strings.EqualFold(next.Hash, k.Hash)
	if same && !sameTorrent {
		n.count(nextSameTorrent)
		return
	}
	nk := warmup.FileKey{Hash: strings.ToLower(next.Hash), FileIdx: next.FileIndex}
	r := &nextRequest{show: show, key: nk, size: next.Size, same: same,
		sourceGuard: sourceGuard, destGuard: destGuard, ticket: warmer.NewNextTicket()}
	n.mu.Lock()
	if owner != nil {
		if owner.stopped {
			n.mu.Unlock()
			n.count(nextStopped)
			return
		}
		owner.show = show
	}
	if current := n.inflight[show]; current != nil {
		switch {
		case current.key == nk:
			current.holds.add(owner)
		case current.alternate != nil && current.alternate.key == nk:
			current.alternate.holds.add(owner)
		case owner != nil:
			r.holds.add(owner)
			current.alternate = r
		}
		n.mu.Unlock()
		n.count(nextInFlight)
		return
	}
	r.holds.add(owner)
	n.inflight[show] = r
	n.mu.Unlock()
	if outcome := n.queue(r); outcome != "" {
		n.count(outcome)
	}
}

func (n *nextEpisodeWarm) queue(r *nextRequest) string {
	release := func() {
		n.mu.Lock()
		if n.inflight[r.show] == r {
			delete(n.inflight, r.show)
		}
		n.mu.Unlock()
	}
	blocked := func() bool { return warmContextBlocked(r.sourceGuard) || warmContextBlocked(r.destGuard) }
	if enabled, same := n.on(); !enabled || r.same && !same || blocked() || r.ticket.Withdrawn() {
		release()
		if r.ticket.Withdrawn() {
			return nextStopped
		}
		n.skipPolicy(r.sourceGuard, r.destGuard)
		return ""
	}
	warm, err := n.room(r.key, r.size)
	switch {
	case r.ticket.Withdrawn():
		release()
		return nextStopped
	case blocked():
		release()
		n.skipPolicy(r.sourceGuard, r.destGuard)
		return ""
	case errors.Is(err, warmup.ErrNoRoom):
		release()
		return nextNoRoom
	case err != nil:
		release()
		n.logf("WARNING: [WarmNext] cannot check the cache for the next episode: %v", err)
		return nextError
	case warm:
		release()
		return nextAlreadyWarm
	}
	done := func() {
		release()
		if r.ticket.Withdrawn() {
			n.withdrawn.Add(1)
		}
	}
	if !n.add(r.key.Hash, warmer.File{Index: r.key.FileIdx, Size: r.size}, r.ticket, done, r.sourceGuard, r.destGuard) {
		release()
		if r.ticket.Withdrawn() {
			return nextStopped
		}
		if blocked() {
			return ""
		}
		return nextError
	}
	return nextQueued
}

func (n *nextEpisodeWarm) count(outcome string) { n.counts[outcome].Add(1) }

// collectWarmNextProm writes flodni_warm_next_episode_total with every outcome present.
// A nil instance reports zeros.
func collectWarmNextProm(w *promtext.Writer, n *nextEpisodeWarm) {
	s := make([]promtext.Sample, 0, len(nextOutcomes))
	for _, o := range nextOutcomes {
		var v int64
		if n != nil {
			v = n.counts[o].Load()
		}
		s = append(s, promSample(v, lbl("outcome", o)))
	}
	w.Counter("flodni_warm_next_episode_total",
		"Confirmed plays of a library episode seen with warm_next_episode on, by outcome: queued (the next episode's windows were handed to the warmer), no_next (no next episode in the library), same_torrent (the next episode is a file of the playing torrent and warm_next_episode_same_torrent is off), no_room (the cache has no room without evicting), already_warm, in_flight (a fill for the show is still running), stopped (before admission) and error. Zero while warm_next_episode is off.",
		s...)
	var withdrawn int64
	if n != nil {
		withdrawn = n.withdrawn.Load()
	}
	w.Counter("flodni_warm_next_episode_withdrawn_total", "Accepted next-episode requests withdrawn before first dispatch after the last known source stopped.", promSample(withdrawn))
}
