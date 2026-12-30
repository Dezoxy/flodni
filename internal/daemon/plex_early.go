package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"flodni/internal/vfs"
)

const (
	earlyPlexLifetime = 5 * time.Second
	earlyPlexLimit    = 32
)

// Keep only the identity needed to recheck the mapped link and physical
// stub. Never retain the webhook, title, player or stream URL.
type earlyPlexTarget struct {
	prefix, library, link string
	path                  string
	file                  tailFillTarget
	section               string
	inode                 os.FileInfo
}

// Only a single explicitly mapped library symlink can authorize a missed
// start. Inspect the physical stub, never the virtual media it represents.
func resolveEarlyPlex(file string) (earlyPlexTarget, bool) {
	var zero earlyPlexTarget
	cfg := gc()
	if cfg == nil || len(cfg.PlexPathMap) == 0 || len(file) > 4096 || !filepath.IsAbs(file) || filepath.Clean(file) != file || !strings.EqualFold(filepath.Ext(file), ".mkv") ||
		!filepath.IsAbs(cfg.PhysicalSourcePath) || !filepath.IsAbs(cfg.FuseMountPath) {
		return zero, false
	}
	m, err := newSubtitlePartMatcher(cfg.PhysicalSourcePath, cfg.FuseMountPath, cfg.PlexPathMap)
	if err != nil {
		return zero, false
	}
	defer m.close()
	local, library, link := m.translate(file)
	if _, under := subtitleRelativePath(m.mount, local); under || library == "" || link == "." {
		return zero, false
	}
	target := m.libraryTarget(file, library, link)
	rel, ok := subtitleRelativePath(m.mount, target)
	if !ok || (!strings.HasPrefix(rel, "tv/") && !strings.HasPrefix(rel, "movies/")) {
		return zero, false
	}
	section := "show"
	if strings.HasPrefix(rel, "movies/") {
		section = "movie"
	}
	meta, info := m.stubMetadata(target)
	if meta == nil {
		return zero, false
	}
	hash, id := vfs.ExtractHashAndIndex(meta.URL)
	t := readinessTarget{Hash: hash, FileIndex: id, Size: meta.Size, FusePath: rel}
	if !t.valid() || !t.matches(meta.URL, meta.Size) || coldRelease(hash) {
		return zero, false
	}
	return earlyPlexTarget{
		prefix:  strings.Clone(filepath.Clean(strings.TrimSuffix(file, link))),
		library: library, link: strings.Clone(link), section: section,
		path: filepath.Join(cfg.PhysicalSourcePath, rel), inode: info,
		file: tailFillTarget{hash: strings.Clone(hash), fileID: id, size: meta.Size},
	}, true
}

func (x earlyPlexTarget) current() bool {
	y, ok := resolveEarlyPlex(filepath.Join(x.prefix, x.link))
	return ok && x.same(y)
}

func (x earlyPlexTarget) same(y earlyPlexTarget) bool {
	return x.prefix == y.prefix && x.path == y.path && x.file == y.file && x.library == y.library && x.link == y.link &&
		os.SameFile(x.inode, y.inode) && x.inode.ModTime().Equal(y.inode.ModTime())
}

// A verified episode identifies a file, even when a sibling has the same
// name or series ID. A reused path alone cannot identify its current owner.
func (x earlyPlexTarget) registered(entries []exactMatchEntry, stop bool) *PlaybackState {
	for _, e := range entries {
		if e.path == x.path && e.state != nil {
			e.state.mu.RLock()
			defer e.state.mu.RUnlock()
			if x.ownsLocked(e.state, stop) {
				return e.state
			}
			break
		}
	}
	return nil
}

func (x earlyPlexTarget) matchesSession(s *TTFFSession) bool {
	return s != nil && !s.closed.Load() && s.hash == x.file.hash && s.fileIndex == x.file.fileID && s.size == x.file.size
}

// Recheck under the playback lock when applying the event. An Open can
// replace the resolved target before publishing a session, and a session
// shared by hash can still refer to the previous file in the same pack.
func (x earlyPlexTarget) ownsLocked(ps *PlaybackState, stop bool) bool {
	current, _ := app.playbackRegistry.Load(x.path)
	if current != ps || ps.removed.Load() || ps.Path != x.path || ps.Hash != x.file.hash {
		return false
	}
	id, resolved := tailFillTargets.Load(x.path)
	// Detach removes the session and then stores its resume record under
	// plays.mu. Observe both together, in the same lock order as Open.
	plays.mu.Lock()
	raw, active := sessions.Load(x.path)
	closed, paused := lastClosed.Load(x.path)
	plays.mu.Unlock()
	if ps.restored && !active {
		// SQLite has a path and hash but no file index. Before session
		// publication a matching resolved target still permits only a stop.
		_, pumping := app.activePumps.Load(x.path)
		return stop && ps.IsHealthy && !ps.IsStopped && (!resolved || id == x.file) &&
			!paused && !pumping && !anyLiveHandleFor(x.path)
	}
	// Open publishes its resolved target and session before it can clear restored.
	if ps.restored && raw.(*TTFFSession).opening.Load() == 0 {
		return false
	}
	if id != x.file || active && !x.matchesSession(raw.(*TTFFSession)) {
		return false
	}
	if paused {
		c := closed.(closedInfo)
		if c.hash != x.file.hash || c.fileIndex != x.file.fileID || c.size != x.file.size {
			return false
		}
	}
	// A resolved cold reader can outlive a policy change. The pending
	// handoff still rejects every cold handle in consume.
	c := ps.coldStub
	return c == nil || c.path == x.path && c.hash == x.file.hash && c.index == x.file.fileID && c.size == x.file.size
}

type earlyPlexStart struct {
	target         earlyPlexTarget
	received       time.Time // earliest receipt fixes the deadline for the entire target
	latest, played time.Time
	anonymous      time.Time // newest unidentified play or resume
	viewers        viewerEvidence
	first          map[uint64]earlyPlexProof // earliest live proof per retained player, including anonymous
	done           chan struct{}
}

type earlyPlexProof struct {
	received, played   time.Time
	latest, latestPlay time.Time
}

func (p *earlyPlexStart) add(viewer uint64, at time.Time, play bool) {
	if at.Before(p.received) {
		p.received = at
	}
	if at.After(p.latest) {
		p.latest = at
	}
	if play && at.After(p.played) {
		p.played = at
	}
	if viewer == 0 && at.After(p.anonymous) {
		p.anonymous = at
	}
	p.viewers.record(viewer, at, play)
	if p.first == nil {
		p.first = make(map[uint64]earlyPlexProof)
	}
	proof := p.first[viewer]
	if proof.received.IsZero() || at.Before(proof.received) {
		proof.received = at
	}
	if play && (proof.played.IsZero() || at.Before(proof.played)) {
		proof.played = at
	}
	if at.After(proof.latest) {
		proof.latest = at
	}
	if play && at.After(proof.latestPlay) {
		proof.latestPlay = at
	}
	p.first[viewer] = proof
	if len(p.viewers.receipts) == maxViewerEvidence {
		// A full ticket can replace its oldest receipt or decline a late
		// arrival. Keep no extra player fingerprints in either case.
		for id := range p.first {
			if id != 0 && !slices.ContainsFunc(p.viewers.receipts, func(r viewerReceipt) bool { return r.id == id }) {
				delete(p.first, id)
			}
		}
	}
}

// A later duplicate can advance the latest timestamp while the handle
// is being published or rechecked. Only evidence predating this Open can
// confirm it. A stopped player cannot contribute an earlier start.
func (p *earlyPlexStart) forOpen(opened time.Time) *earlyPlexStart {
	if !p.latest.After(opened) {
		return p
	}
	q := &earlyPlexStart{target: p.target, received: p.received}
	q.viewers.readersThrough = p.viewers.readersThrough
	include := func(id uint64, latest time.Time) {
		proof := p.first[id]
		if latest.After(opened) {
			latest = proof.received
		}
		if latest.IsZero() || latest.After(opened) {
			return
		}
		q.add(id, latest, false)
		played := proof.latestPlay
		if played.After(opened) {
			played = proof.played
		}
		if !played.IsZero() && !played.After(opened) {
			q.add(id, played, true)
		}
	}
	include(0, p.anonymous)
	for _, r := range p.viewers.receipts {
		if r.stopped {
			q.viewers.merge(r)
		} else {
			include(r.id, r.at)
		}
	}
	// A stopped ID alone can protect an ordinary owner during recheck.
	// confirm rechecks the owner under its lock before merging the stop.
	if !q.live() && (len(q.viewers.receipts) == 0 || !playbackConfirmed(p.target.path)) {
		return nil
	}
	return q
}

func (p *earlyPlexStart) live() bool {
	return !p.anonymous.IsZero() || p.viewers.active(time.Now()) > 0
}

// Only the identical mapped link and stub can narrow a stop to one
// fingerprint. Keep its tombstone across Open to reject duplicate stops.
func (p *earlyPlexStart) survives(target earlyPlexTarget, viewer uint64, at time.Time) bool {
	named := viewer != 0 && p.target.same(target) && len(p.viewers.receipts) != 0
	for id, proof := range p.first {
		if named && id != 0 && id != viewer || proof.received.After(at) {
			continue
		}
		if !proof.latest.After(at) {
			delete(p.first, id)
			continue
		}
		// The stop invalidates the first proof. Retain the newer one
		// before a further duplicate can move the latest past Open.
		if !proof.played.After(at) {
			proof.played = proof.latestPlay
		}
		if proof.played.After(at) {
			proof.received = proof.played
		} else {
			proof.received = proof.latest
			proof.played, proof.latestPlay = time.Time{}, time.Time{}
		}
		p.first[id] = proof
	}
	if !p.anonymous.After(at) {
		p.anonymous = time.Time{}
	}
	if !p.viewers.anonymousPlay.After(at) {
		p.viewers.anonymousPlay = time.Time{}
	}
	if named {
		p.viewers.merge(viewerReceipt{id: viewer, at: at, stopped: true})
		p.viewers.markDeparture(at, time.Time{})
		// A competing normal match can still need the stopped ID.
		// Its tombstone can never start playback by itself.
		return p.live() || playbackConfirmed(p.target.path)
	}
	if !p.latest.After(at) {
		return false
	}
	// A delayed ambiguous stop cancels only earlier starts.
	p.viewers.receipts = slices.DeleteFunc(p.viewers.receipts, func(r viewerReceipt) bool {
		return !r.at.After(at)
	})
	if !p.played.After(at) {
		p.played = time.Time{}
	}
	return p.live()
}

type earlyPlexStarts struct {
	mu      sync.Mutex
	pending map[string]*earlyPlexStart
	barrier time.Time
}

func (e *earlyPlexStarts) offer(ctx context.Context, file, section string, received time.Time, play bool, viewer uint64) {
	target, ok := resolveEarlyPlex(file)
	if !ok || target.section != section {
		return
	}
	e.offerTarget(ctx, target, received, play, viewer)
}

func (e *earlyPlexStarts) offerTarget(ctx context.Context, target earlyPlexTarget, received time.Time, play bool, viewer uint64) {
	e.mu.Lock()
	// An earlier handoff may have committed while this lookup was in
	// flight. Wait outside the lock, then check the barriers again.
	for p := e.pending[target.path]; p != nil && p.done != nil; p = e.pending[target.path] {
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-p.done:
		}
		e.mu.Lock()
	}
	now := time.Now()
	for path, p := range e.pending {
		if p.done == nil && now.Sub(p.received) >= earlyPlexLifetime {
			delete(e.pending, path)
		}
	}
	// A burst of repeated notifications must not keep an old ticket alive.
	p := e.pending[target.path]
	if ctx.Err() != nil || !received.After(e.barrier) || now.Sub(received) >= earlyPlexLifetime ||
		p != nil && !p.target.same(target) || p == nil && len(e.pending) >= earlyPlexLimit {
		e.mu.Unlock()
		return
	}
	// A normal match can win while this path is being resolved, even
	// before Open publishes the handle. Its playback state is the fence.
	if raw, ok := app.playbackRegistry.Load(target.path); ok {
		ps := raw.(*PlaybackState)
		ps.mu.RLock()
		// A distinct owner can still join the very Open that beat its
		// lookup. It must pass the full handoff checks below.
		joining := viewer != 0 && ps.IsHealthy && !ps.OpenedAt.Before(received)
		stale := !received.After(ps.ConfirmedAt) && !joining
		ps.mu.RUnlock()
		if stale {
			e.mu.Unlock()
			return
		}
	}
	if e.pending == nil {
		e.pending = make(map[string]*earlyPlexStart)
	}
	if p == nil {
		p = &earlyPlexStart{target: target, received: received}
		e.pending[target.path] = p
	}
	p.add(viewer, received, play)
	e.mu.Unlock()
	// Open publishes its handle before checking pending. Check the other
	// direction too, in case the handle arrived during path resolution.
	e.consumePublished(ctx, target.path, received)
}

func (e *earlyPlexStarts) consumePublished(ctx context.Context, path string, received time.Time) {
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.path == path && !h.openedAt.Before(received) && h.cold == nil && !h.released.Load() {
			e.consume(ctx, h)
			return false
		}
		return true
	})
}

// Compete with offers and claims atomically, without fencing an unrelated
// file. Only a stop or teardown needs the conservative global barrier.
func (e *earlyPlexStarts) confirmMatched(path string, ps *PlaybackState, received time.Time, play bool, warming ...*nextWarmEvent) bool {
	started, _ := e.confirmViewerMatched(path, ps, received, play, 0, nil, warming...)
	return started
}

func (e *earlyPlexStarts) confirmViewerMatched(path string, ps *PlaybackState, received time.Time, play bool, viewer uint64, episode *earlyPlexTarget, warming ...*nextWarmEvent) (started, accepted bool) {
	e.mu.Lock()
	generation := redialGeneration(path, received, nil)
	ps.mu.Lock()
	anonymous := episode != nil && viewer == 0
	if (episode == nil || episode.ownsLocked(ps, false)) && (!anonymous || received.After(ps.mappedAnonymousStop)) {
		started, accepted = ps.confirmSourceLocked(received, play, false, generation, viewer, warming...)
		if accepted && anonymous && received.After(ps.mappedAnonymousStart) {
			ps.mappedAnonymousStart = received
		}
	}
	ps.mu.Unlock()
	var done chan struct{}
	if p := e.pending[path]; accepted && p != nil && !p.received.After(received) {
		done = p.done
		// A normal match owns the transition, but another parked player
		// still needs the handle and stub checks before joining it.
		if done == nil && len(p.viewers.receipts) == 0 {
			delete(e.pending, path)
		}
	}
	e.mu.Unlock()
	if done != nil {
		<-done
	}
	return started, accepted
}

// Stop may reach the handler before a slower play even finishes parsing.
// Fence such in-flight starts globally, but preserve other parked viewers
// when the stop identifies a single mapped file.
func (e *earlyPlexStarts) stop(ctx context.Context, files []string, section string, received time.Time, viewer uint64) (string, earlyPlexTarget) {
	var target earlyPlexTarget
	var report string
	if len(files) == 1 {
		report = files[0]
		target, _ = resolveEarlyPlex(report)
		if viewer != 0 && (target.section != section || !uniqueViewerPath(target.path, snapshotPlaybackEntries())) {
			viewer = 0
		}
	}
	first := e.cancel(target, report, received, viewer)
	if first.IsZero() {
		return "", target
	}
	// A normal confirmation can race Open and then stop before the
	// recheck completes. Validate the surviving ticket against that
	// live Open before the ordinary stop can tear down its owner.
	if playbackConfirmed(target.path) {
		e.consumePublished(ctx, target.path, first)
	}
	return target.path, target
}

func (e *earlyPlexStarts) invalidate(path string, at time.Time) {
	e.cancel(earlyPlexTarget{path: path}, "", at, 0)
}

func (e *earlyPlexStarts) cancel(target earlyPlexTarget, report string, at time.Time, viewer uint64) time.Time {
	var first time.Time
	var wait []chan struct{}
	e.mu.Lock()
	if at.After(e.barrier) {
		e.barrier = at
	}
	for key, p := range e.pending {
		// A remapped link may now resolve to another file. Cancel both.
		sameLink := report != "" && filepath.Join(p.target.prefix, p.target.link) == report
		if target.path != "" && key != target.path && !sameLink {
			continue
		}
		if !p.received.After(at) {
			if p.done != nil {
				wait = append(wait, p.done)
				continue
			}
			if !p.survives(target, viewer, at) {
				delete(e.pending, key)
				continue
			}
		}
		// The first receipt may belong to the player who just stopped.
		// Its stop can still protect a different owner. forOpen checks
		// each surviving start against the chosen handle separately.
		if p.target.same(target) {
			first = p.received
		}
	}
	e.mu.Unlock()
	// If confirmation already committed, order its side effects before the
	// ordinary stop or teardown. No I/O is performed under the handoff lock.
	for _, done := range wait {
		<-done
	}
	return first
}

func (e *earlyPlexStarts) consume(ctx context.Context, h *MkvHandle) {
	e.mu.Lock()
	p := e.pending[h.path]
	if p == nil || h.openedAt.Before(p.received) {
		e.mu.Unlock()
		return
	}
	received := p.received
	e.mu.Unlock()
	t := p.target
	h.mu.Lock()
	want := readinessTarget{Hash: t.file.hash, FileIndex: t.file.fileID, Size: t.file.size}
	match := h.cold == nil && h.hash == t.file.hash && h.openHash == h.hash && h.fileID == t.file.fileID && want.matches(h.url, h.size)
	h.mu.Unlock()
	valid := match && time.Since(received) < earlyPlexLifetime && t.current() && uniqueViewerPath(h.path, snapshotPlaybackEntries())
	e.mu.Lock()
	// The resolving webhook may already be starting this pump. Let it
	// finish before Open can attempt an ordinary proactive start.
	if done := p.done; done != nil {
		e.mu.Unlock()
		<-done
		return
	}
	if e.pending[h.path] != p {
		e.mu.Unlock()
		return
	}
	eligible := p.forOpen(h.openedAt)
	if eligible == nil {
		e.mu.Unlock()
		return
	}
	raw, _ := app.playbackRegistry.Load(h.path)
	ps, _ := raw.(*PlaybackState)
	_, live := app.activeHandles.Load(h)
	id, _ := tailFillTargets.Load(h.path)
	current, _ := sessions.Load(h.path)
	s, _ := current.(*TTFFSession)
	if !valid || !t.matchesSession(s) || !live || h.released.Load() || id != t.file || ps == nil || ps.Hash != t.file.hash ||
		time.Since(p.received) >= earlyPlexLifetime || ctx.Err() != nil ||
		!eligible.confirm(ps, h) {
		delete(e.pending, h.path)
		e.mu.Unlock()
		return
	}
	p.done = make(chan struct{})
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.pending, h.path)
		close(p.done)
		e.mu.Unlock()
	}()
	noteConfirmedLate(h.path)
	invalidateConfirmed()
	noteSubtitlePassPressure()
	// Confirm immediately but leave persistence to periodic cleanup or stop.
	// No played-file protection mark or next-episode warming from this fallback.
	playbackStarts.Add(1)
	prioritizePlayback(t.file.hash)
	if h.claimPumpStart() {
		h.startPumpWithResume(t.file.hash, t.file.fileID, false)
	}
	// Receipt was counted once as unmatched. Refresh health without arming
	// refusal of unrelated readers, which still needs a match at receipt.
	webhookStatus.noteRecoveredWebhook()
}

// Publish all receipts with the transition. A competing confirmation can
// already own the start and its side effects. In that case merge only
// verified owners, ordered by the original webhook times.
func (p *earlyPlexStart) confirm(ps *PlaybackState, h *MkvHandle) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	started := !ps.IsHealthy
	if !p.live() && (started || ps.viewers.active(time.Now()) == 0) {
		return false
	}
	if started {
		if !p.received.After(ps.ConfirmedAt) {
			return false
		}
		if _, accepted := ps.confirmSourceLocked(p.latest, false, true, redialGeneration(h.path, p.latest, h), 0); !accepted {
			return false
		}
	} else if len(p.viewers.receipts) == 0 || ps.superseded() || ps.IsStopped || ps.ConfirmedAt.Before(h.openedAt) {
		return false
	}
	for _, r := range p.viewers.receipts {
		// Leave an ordinary confirmation for the same player to the
		// ordinary stop. Otherwise its last stop would look duplicated.
		if r.stopped && slices.ContainsFunc(ps.viewers.receipts, func(cur viewerReceipt) bool {
			return cur.id == r.id && !cur.stopped
		}) {
			continue
		}
		ps.viewers.merge(r)
	}
	if p.target.section == "show" && p.anonymous.After(ps.mappedAnonymousStart) {
		ps.mappedAnonymousStart = p.anonymous
	}
	ps.viewers.record(0, p.viewers.anonymousPlay, true)
	ps.viewers.markDeparture(p.viewers.readersThrough, time.Time{})
	if p.played.After(ps.SessionStart) {
		ps.SessionStart = p.played
	}
	return started
}

// A recovered start may run inside FUSE Open. As with noteUnconfirmedRead,
// keep the rate-limited SQLite timestamp write off that goroutine.
func (m *webhookMarks) noteRecoveredWebhook() {
	if at, due := m.stamp(&m.matched); due {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.persist(markPlayWebhookMatched, at)
		}()
	}
	m.hashers.Store(0)
	m.others.Store(0)
	m.evaluate(webhookWarnDays())
}
