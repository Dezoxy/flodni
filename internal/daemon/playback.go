package daemon

import (
	"flodni/internal/gostorm/web"
	"flodni/internal/metadb"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/cespare/xxhash/v2"
)

// PlaybackState traccia lo stato di una sessione di visione reale
type PlaybackState struct {
	removed     atomic.Bool // a matched webhook can outlive library invalidation
	mu          sync.RWMutex
	Path        string
	Hash        string // InfoHash for GoStorm priority management
	ImdbID      string // IMDB ID from MKV line 4, used for webhook matching
	OpenedAt    time.Time
	ConfirmedAt time.Time // Set when Plex webhook arrives
	// SessionStart is when a media.play webhook last started a session for this file. Resume,
	// pause and stop leave it alone: it is what says which handles opened before the player.
	SessionStart time.Time
	IsHealthy    bool // Confirmed by Plex
	IsStopped    bool // Set on explicit media.stop webhook
	// V750: Inferred playback detection (self-healing when webhook is lost)
	ReadCount   int64
	LastSeekOff int64
	LastReadAt  time.Time

	restored bool // restored from SQLite, before any live Open or webhook transition

	// Anonymous mapped episode receipts, under mu. Resume advances the
	// start fence without changing SessionStart. Only a final stop fences starts.
	mappedAnonymousStart, mappedAnonymousStop time.Time

	// A resume after a final stop keeps SessionStart. Fence pending
	// first fills without resetting grace on a healthy resume.
	stopEpoch uint64 // in memory only, under mu
	viewers   viewerEvidence

	nextWarm nextSource // ps.mu then nextEpisodeWarm.mu, no playback decisions

	redialAfter      time.Time
	redialGeneration uint64 // in-memory proof for the optional retry only

	coldStub       *coldStub // enough identity for a webhook before the first read
	coldInferredAt time.Time // observed contiguous reads, independently of the resume offset
	coldConfirmed  bool      // a play/resume was confirmed, so a later stop must be persisted
}

// A cold open can replace the registry entry before invalidation retires
// the previous state. A matched webhook or delayed save still holds it.
func (ps *PlaybackState) superseded() bool {
	current, ok := app.playbackRegistry.Load(ps.Path)
	return ps.removed.Load() || (ok && current != ps)
}

func (ps *PlaybackState) SetHealthy(healthy bool) {
	ps.mu.Lock()
	ps.setHealthyLocked(healthy)
	ps.redialAfter, ps.redialGeneration = ps.ConfirmedAt, 0
	ps.mu.Unlock()
	savePlaybackStateToDB(ps)
}

// The normal match and a delayed start compete for the same transition.
// Only its owner records a start. Persist separately, outside both locks.
func (ps *PlaybackState) confirmWebhook(received time.Time, play, early bool, warming ...*nextWarmEvent) bool {
	started, _ := ps.confirmSource(received, play, early, redialGeneration(ps.Path, received, nil), 0, warming...)
	return started
}

func (ps *PlaybackState) confirmSource(received time.Time, play, early bool, generation, viewer uint64, warming ...*nextWarmEvent) (started, accepted bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.confirmSourceLocked(received, play, early, generation, viewer, warming...)
}

func (ps *PlaybackState) confirmSourceLocked(received time.Time, play, early bool, generation, viewer uint64, warming ...*nextWarmEvent) (started, accepted bool) {
	if ps.superseded() || viewer != 0 && ps.viewers.stoppedSince(viewer, received) {
		return false, false
	}
	started = !ps.IsHealthy
	if early && (!started || !received.After(ps.ConfirmedAt)) {
		return false, false
	}
	ps.viewers.record(viewer, received, play)
	confirmPlay(ps.Path, ps.Hash, started)
	if len(warming) != 0 && warming[0] != nil {
		warming[0].confirmLocked(ps, started, play)
	}
	ps.IsStopped = false
	ps.setHealthyLocked(true)
	// Order retry evidence by receipt. A delayed play must neither
	// undo a stop nor displace a newer valid confirmation.
	if received.After(ps.redialAfter) {
		ps.redialAfter, ps.redialGeneration = received, generation
	}
	if play && received.After(ps.SessionStart) {
		ps.SessionStart = received
	}
	return started, true
}

func (ps *PlaybackState) setHealthyLocked(healthy bool) {
	if ps.IsHealthy && !healthy {
		ps.stopEpoch++
	}
	ps.restored = false
	ps.IsHealthy = healthy
	ps.ConfirmedAt = time.Now()
	if !healthy {
		ps.viewers.finish(ps.ConfirmedAt)
		ps.coldInferredAt = time.Time{}
	} else if ps.coldStub != nil {
		ps.coldConfirmed = true
	}
}

// V750: Determine if this path shows evidence of active playback,
// even without a webhook confirmation.
func (ps *PlaybackState) IsInferredPlayback() bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.IsHealthy || ps.IsStopped {
		return false
	}
	now := time.Now()
	if ps.coldStub != nil {
		return !ps.coldInferredAt.IsZero() && now.Sub(ps.coldInferredAt) < 10*time.Minute
	}
	active := !ps.LastReadAt.IsZero() && now.Sub(ps.LastReadAt) < 10*time.Minute
	significantReads := ps.ReadCount >= 3
	streaming := ps.LastSeekOff > 2*1024*1024 // >2MB offset = real playback, not scanner
	return active && significantReads && streaming
}

func (ps *PlaybackState) coldIdentity() *coldStub {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.coldStub
}

func playbackEpisodeAgrees(path string, ps *PlaybackState, section string, season, episode optInt) bool {
	return section != "show" || ps.coldIdentity() == nil || fileAgrees(path, section, season, episode, optInt{})
}

func (ps *PlaybackState) GetOpenedAt() time.Time {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.OpenedAt
}

func (ps *PlaybackState) GetImdbID() string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.ImdbID
}

// LastSignOfLife is the later of the open and the webhook confirmation.
func (ps *PlaybackState) LastSignOfLife() time.Time {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.ConfirmedAt.After(ps.OpenedAt) {
		return ps.ConfirmedAt
	}
	return ps.OpenedAt
}

// sessionStartedAt is when a play webhook last started a session for the file, zero if none
// did (a restart, or a playback only inferred from reads).
func (ps *PlaybackState) sessionStartedAt() time.Time {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.SessionStart
}

func (ps *PlaybackState) GetStatus() bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.IsHealthy
}

// playbackOpen reports whether anyone may be watching: a read-ahead pump is running, or
// a session confirmed by the media server (or inferred from its reads) still has a live
// FUSE handle. States restored at start stay confirmed with no handle, so the handle is
// what says the stream is open. Warm on add pauses on it. The answer is cached for one
// second: every worker and every fill poll asks.
func playbackOpen() bool {
	playbackOpenCache.mu.Lock()
	defer playbackOpenCache.mu.Unlock()
	now := playbackOpenNow()
	if !playbackOpenCache.at.IsZero() && now.Sub(playbackOpenCache.at) < time.Second {
		return playbackOpenCache.v
	}
	playbackOpenCache.v = computePlaybackOpen()
	playbackOpenCache.at = now
	return playbackOpenCache.v
}

var (
	playbackOpenNow   = time.Now
	playbackOpenCache struct {
		mu sync.Mutex
		at time.Time
		v  bool
	}
)

func computePlaybackOpen() bool {
	open := false
	app.activePumps.Range(func(_, _ any) bool { open = true; return false })
	if open {
		return true
	}
	app.playbackRegistry.Range(func(k, v any) bool {
		ps, ok := v.(*PlaybackState)
		if !ok {
			return true
		}
		confirmed := ps.GetStatus()
		if !confirmed && !ps.IsInferredPlayback() {
			return true
		}
		open = anyLiveHandleMatching(k.(string), func(h *MkvHandle) bool {
			return h.cold == nil || h.cold.resolved.Load() && (confirmed || h.cold.proved.Load())
		})
		return !open
	})
	return open
}

// confirmedPlayingSessions counts the sessions the media server confirmed (webhook, no
// stop) that still have a live FUSE handle: the sessions an engine restart would
// interrupt. States restored at start stay confirmed with no handle, so the handle says
// the stream is open. Inferred playback is not counted: it is a guess from read patterns.
func confirmedPlayingSessions() int {
	n := 0
	app.playbackRegistry.Range(func(k, v any) bool {
		ps, ok := v.(*PlaybackState)
		if !ok || !ps.GetStatus() {
			return true
		}
		ps.mu.RLock()
		stopped := ps.IsStopped
		ps.mu.RUnlock()
		if !stopped && anyLiveHandleFor(k.(string)) {
			n++
		}
		return true
	})
	return n
}

// startPumpAtOpen decides whether Open() starts the read-ahead pump (Dezoxy fork).
func startPumpAtOpen(pumpOnOpen, confirmedPlayback bool) bool {
	return pumpOnOpen || confirmedPlayback
}

// isScanRead reports whether a handle is being probed. Cold releases require playback
// evidence regardless of pump_on_open. Other handles retain the existing pump behavior.
func isScanRead(h *MkvHandle) bool {
	if h.cold == nil && (gc().PumpOnOpen || h.hasSlot.Load()) {
		return false
	}
	if val, ok := app.playbackRegistry.Load(h.path); ok {
		if ps, ok := val.(*PlaybackState); ok {
			if ps.GetStatus() {
				return false
			}
			if h.cold == nil || h.cold.proved.Load() {
				return !ps.IsInferredPlayback()
			}
		}
	}
	return true
}

// scanFetchSize sizes a scan read's network fetch: the rest of the head window when the
// read lands in it, so one fetch fills it, otherwise only the bytes asked for. Never more
// than the normal read-ahead.
func scanFetchSize(off, target, headSize, readAhead int64) int64 {
	size := target
	if off < headSize && headSize-off > size {
		size = headSize - off
	}
	if size > readAhead {
		size = readAhead
	}
	if size < target {
		size = target
	}
	return size
}

// playbackConfirmed reports a webhook-confirmed (healthy) playback for path.
func playbackConfirmed(path string) bool {
	if val, ok := app.playbackRegistry.Load(path); ok {
		if ps, ok := val.(*PlaybackState); ok {
			return ps.GetStatus()
		}
	}
	return false
}

// exactMatchEntry is one playbackRegistry entry: a virtual path and its state.
type exactMatchEntry struct {
	path  string
	state *PlaybackState
}

// exactMatchKeys carries the webhook-side keys used by pass-1 matching.
type exactMatchKeys struct {
	imdbID          string
	basenames       []string
	section         string
	season, episode optInt
	// mappedBasenames is asked only when no basename matched, before the IMDB id: the
	// stub names the library's symlinks point to (pathMapStubNames). Nil means off.
	mappedBasenames func() []string
	// linked breaks a tie between several IMDb candidates (linked_stubs.go). Nil means off.
	linked linkedSnap
}

// findExactMatchRule selects the pass-1 match among the registry entries.
//
// The hash suffix is deliberately NOT a key: every episode of a season pack shares
// the same hash8 in its filename (HashPrefix = hash[:8]), so a suffix-only match can
// bind the wrong episode — e.g. the media.stop of E01 killing the pump of E02 that
// is actually playing. The filename (physical identity) wins over the IMDB ID
// (metadata identity), which also protects against an IMDB id polluted by a
// previous mis-matched media.play.
//
// It also says which rule matched: ruleBasename, rulePathMap, ruleIMDB or ruleLinked
// (ruleNone when nothing did). The path map sits between the file name and the IMDB id.
// When several entries carry the IMDB id, the only one a library symlink points at wins
// as ruleLinked; with none or several linked, the first stays the match, as before.
func findExactMatchRule(keys exactMatchKeys, entries []exactMatchEntry) (string, *PlaybackState, int) {
	byBase := func(names []string) (string, *PlaybackState) {
		for _, e := range entries {
			if e.state == nil {
				continue
			}
			base := filepath.Base(e.path)
			for _, want := range names {
				if want == base {
					return e.path, e.state
				}
			}
		}
		return "", nil
	}
	if p, s := byBase(keys.basenames); s != nil {
		return p, s, ruleBasename
	}
	if keys.mappedBasenames != nil {
		if p, s := byBase(keys.mappedBasenames()); s != nil {
			return p, s, rulePathMap
		}
	}
	if keys.imdbID != "" {
		var same []exactMatchEntry
		for _, e := range entries {
			if e.state == nil {
				continue
			}
			if imdb := e.state.GetImdbID(); imdb == keys.imdbID &&
				playbackEpisodeAgrees(e.path, e.state, keys.section, keys.season, keys.episode) {
				same = append(same, e)
			}
		}
		if len(same) > 1 {
			if e, ok := keys.linked.pickEntry(same); ok {
				return e.path, e.state, ruleLinked
			}
		}
		if len(same) > 0 {
			return same[0].path, same[0].state, ruleIMDB
		}
	}
	return "", nil, ruleNone
}

// pathMapStubNames resolves the media server's own file paths through plex_path_map
// (config.PlexPathMap): the longest prefix that matches a path decides, the mapped
// path is checked with one Lstat, and when it is a symlink the base name of its
// target is the stub name. A missing path or a regular file yields nothing. At most one
// Lstat and one Readlink per path, local calls on a read-only bind, no retries.
func pathMapStubNames(files []string, pathMap map[string]string) []string {
	var names []string
	logged := false
	for _, f := range files {
		if !filepath.IsAbs(f) {
			continue // the media server reports absolute paths; a relative one could climb out
		}
		f = filepath.Clean(f)
		best, mapped, root := "", "", ""
		for p, target := range pathMap { // prefixes are cleaned at load: no trailing slash
			if len(p) < len(best) || (p != "/" && f != p && !strings.HasPrefix(f, p+"/")) {
				continue
			}
			best, mapped, root = p, filepath.Join(target, strings.TrimPrefix(f, p)), target
		}
		if mapped == "" || (mapped != root && !strings.HasPrefix(mapped, strings.TrimSuffix(root, "/")+"/")) {
			continue // never look outside the mapped folder
		}
		fi, err := os.Lstat(mapped)
		var dest string
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			dest, err = os.Readlink(mapped)
		} else if err == nil {
			continue // a regular file: not a library symlink
		}
		if err != nil {
			if !logged { // once per webhook: a wrong container path shows up here
				logged = true
				logger.Info(fmt.Sprintf("[PLEX] plex_path_map lookup of %q failed: %v", mapped, err), "mapped", mapped, "err", err)
			}
			continue
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(filepath.Dir(mapped), dest)
		}
		if b := filepath.Base(dest); b != "" && b != "." && b != "/" {
			names = append(names, b)
		}
	}
	return names
}

// lazyPathMapStubNames is pathMapStubNames asked at most once, and only if needed: the
// result is shared by the match and the played mark of one webhook. It returns nil when
// plex_path_map is empty.
func lazyPathMapStubNames(files []string) func() []string {
	var pathMap map[string]string
	if c := gc(); c != nil {
		pathMap = c.PlexPathMap
	}
	if len(pathMap) == 0 || len(files) == 0 {
		return nil
	}
	// The webhook is unauthenticated when no api_token is set: bound the syscalls one
	// post can cause.
	const pathMapMaxFiles = 8
	if len(files) > pathMapMaxFiles {
		files = files[:pathMapMaxFiles]
	}
	var once sync.Once
	var names []string
	return func() []string {
		once.Do(func() { names = pathMapStubNames(files, pathMap) })
		return names
	}
}

// snapshotPlaybackEntries copies the registry into a slice: both pass-1 scans within
// one call see the same entries and order, independent of concurrent registry writes.
func snapshotPlaybackEntries() []exactMatchEntry {
	entries := make([]exactMatchEntry, 0, 16)
	app.playbackRegistry.Range(func(key, value interface{}) bool {
		entries = append(entries, exactMatchEntry{path: key.(string), state: value.(*PlaybackState)})
		return true
	})
	return entries
}

// anyLiveHandleFor reports whether a FUSE handle for path is still registered. It reads
// activeHandles (the live source of truth) instead of globalOpenTracker on purpose: the
// tracker is not decremented when media.stop deletes the pump before Release, so it can
// latch a stale count and would block stops forever.
func anyLiveHandleFor(path string) bool {
	return anyLiveHandleMatching(path, nil)
}

// A warmer also checks that a confirmed cold handle has started reading, or
// that the specific reader earned the inferred playback.
func anyLiveHandleMatching(path string, accepts func(*MkvHandle) bool) bool {
	found := false
	app.activeHandles.Range(func(key, _ interface{}) bool {
		h := key.(*MkvHandle)
		if h.path == path && (accepts == nil || accepts(h)) {
			found = true
			return false
		}
		return true
	})
	return found
}

// anyLiveHandleForHashExcept is anyLiveHandleForHash excluding one path: the file being
// stopped still has its own handle open at webhook time and must not count as a sibling.
func anyLiveHandleForHashExcept(hash, excludePath string) bool {
	if hash == "" {
		return false
	}
	found := false
	app.activeHandles.Range(func(key, _ interface{}) bool {
		h := key.(*MkvHandle)
		if h.path == excludePath {
			return true
		}
		h.mu.Lock()
		hashOf := h.hash
		h.mu.Unlock()
		if hashOf == hash {
			found = true
			return false
		}
		return true
	})
	return found
}

// shouldDropTorrentPriority reports whether a media.stop may deactivate priority for
// the torrent: never while a file other than the one being stopped still has an open
// handle on the same hash (season-pack episodes share it, so priority-off would hit
// the live stream).
func shouldDropTorrentPriority(hash, excludePath string) bool {
	return hash != "" && !anyLiveHandleForHashExcept(hash, excludePath)
}

// Only persistence takes these bounded path locks. A save already
// queued at SQLite must finish before the removed source is forgotten.
var playbackWrites [64]sync.Mutex

func playbackWriteLock(path string) *sync.Mutex {
	return &playbackWrites[xxhash.Sum64String(path)%uint64(len(playbackWrites))]
}

func forgetRemovedPlayback(path, hash string) {
	if stateDB == nil || hash == "" {
		return
	}
	mu := playbackWriteLock(path)
	mu.Lock()
	defer mu.Unlock()
	if current, ok := app.playbackRegistry.Load(path); ok && current.(*PlaybackState).Hash == hash {
		return // a new owner of the same hash can already have saved
	}
	if err := stateDB.DeletePlaybackStateForHash(path, hash); err != nil {
		logger.Warn("Failed to retire playback state", "file", filepath.Base(path), "err", err)
	}
}

// V750: Persist a PlaybackState to SQLite (best-effort)
func savePlaybackStateToDB(ps *PlaybackState) {
	if stateDB == nil {
		return
	}
	mu := playbackWriteLock(ps.Path)
	mu.Lock()
	defer mu.Unlock()
	ps.mu.RLock()
	if ps.superseded() {
		ps.mu.RUnlock()
		return // a delayed save must not overwrite the replacement
	}
	if ps.coldStub != nil && !ps.coldConfirmed {
		ps.mu.RUnlock()
		return // a cold scan must not turn thousands of untouched files into playback rows
	}
	rec := &metadb.PlaybackRecord{
		Path:        ps.Path,
		Hash:        ps.Hash,
		ImdbID:      ps.ImdbID,
		OpenedAt:    ps.OpenedAt,
		ConfirmedAt: ps.ConfirmedAt,
		IsHealthy:   ps.IsHealthy,
		IsStopped:   ps.IsStopped,
		LastReadAt:  ps.LastReadAt,
		ReadCount:   ps.ReadCount,
		LastSeekOff: ps.LastSeekOff,
	}
	ps.mu.RUnlock()
	if err := stateDB.SavePlaybackState(rec); err != nil {
		logger.Info(fmt.Sprintf("[V750] Failed to persist playback state for %s: %v", filepath.Base(rec.Path), err), "file", filepath.Base(rec.Path), "err", err)
	}
}

// V750: Restore PlaybackState from SQLite at boot
func restorePlaybackStates(db *metadb.DB) {
	records, err := db.LoadPlaybackStates(4 * time.Hour)
	if err != nil {
		logger.Info(fmt.Sprintf("[V750] Failed to load playback states: %v", err), "err", err)
		return
	}
	restored := 0
	priorityApplied := 0
	for _, rec := range records {
		if rec.IsHealthy && !rec.ConfirmedAt.IsZero() {
			ps := &PlaybackState{
				Path:        rec.Path,
				Hash:        rec.Hash,
				ImdbID:      rec.ImdbID,
				OpenedAt:    rec.OpenedAt,
				ConfirmedAt: rec.ConfirmedAt,
				IsHealthy:   true,
				restored:    true,
				ReadCount:   rec.ReadCount,
				LastSeekOff: rec.LastSeekOff,
				LastReadAt:  rec.LastReadAt,
			}
			app.playbackRegistry.Store(rec.Path, ps)
			// Restore GoStorm priority
			if rec.Hash != "" {
				hHash := metainfo.NewHashFromHex(rec.Hash)
				if t := web.BTS.GetTorrent(hHash); t != nil {
					t.IsPriority.Store(true)
					t.SetAggressiveMode(true, GetEffectiveConcurrencyLimit())
					priorityApplied++
					logger.Info(fmt.Sprintf("[V750] Priority RESTORED from DB: %s", filepath.Base(rec.Path)), "file", filepath.Base(rec.Path))
				}
			}
			restored++
		}
	}
	logger.Info(fmt.Sprintf("[V750] Restored %d/%d PlaybackStates, %d priorities reapplied", restored, len(records), priorityApplied), "restored", restored, "priority_applied", priorityApplied)
}
