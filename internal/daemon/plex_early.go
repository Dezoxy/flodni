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

type earlyPlexStart struct {
	target         earlyPlexTarget
	received       time.Time // earliest receipt fixes the deadline for the entire target
	latest, played time.Time
	anonymous      time.Time // newest unidentified play or resume
	viewers        viewerEvidence
	done           chan struct{}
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
}

func (p *earlyPlexStart) live() bool {
	return !p.anonymous.IsZero() || p.viewers.active(time.Now()) > 0
}

// Only the identical mapped link and stub can narrow a stop to one
// fingerprint. Keep its tombstone across Open to reject duplicate stops.
func (p *earlyPlexStart) survives(target earlyPlexTarget, viewer uint64, at time.Time) bool {
	if !p.anonymous.After(at) {
		p.anonymous = time.Time{}
	}
	if !p.viewers.anonymousPlay.After(at) {
		p.viewers.anonymousPlay = time.Time{}
	}
	if viewer != 0 && p.target.same(target) && len(p.viewers.receipts) != 0 {
		p.viewers.merge(viewerReceipt{id: viewer, at: at, stopped: true})
		p.viewers.departed = true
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
	started, _ := e.confirmViewerMatched(path, ps, received, play, 0, warming...)
	return started
}

func (e *earlyPlexStarts) confirmViewerMatched(path string, ps *PlaybackState, received time.Time, play bool, viewer uint64, warming ...*nextWarmEvent) (started, accepted bool) {
	e.mu.Lock()
	started, accepted = ps.confirmSource(received, play, false, redialGeneration(path, received, nil), viewer, warming...)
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
func (e *earlyPlexStarts) stop(ctx context.Context, files []string, section string, received time.Time, viewer uint64) string {
	var target earlyPlexTarget
	var report string
	if len(files) == 1 {
		report = files[0]
		target, _ = resolveEarlyPlex(report)
		if viewer != 0 && (target.section != section || !uniqueViewerPath(target.path, snapshotPlaybackEntries())) {
			viewer = 0
		}
	}
	latest := e.cancel(target, report, received, viewer)
	if latest.IsZero() {
		return ""
	}
	// A normal confirmation can race Open and then stop before the
	// recheck completes. Validate the surviving ticket against that
	// live Open before the ordinary stop can tear down its owner.
	if playbackConfirmed(target.path) {
		e.consumePublished(ctx, target.path, latest)
	}
	return target.path
}

func (e *earlyPlexStarts) invalidate(path string, at time.Time) {
	e.cancel(earlyPlexTarget{path: path}, "", at, 0)
}

func (e *earlyPlexStarts) cancel(target earlyPlexTarget, report string, at time.Time, viewer uint64) time.Time {
	var latest time.Time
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
		// A stop parsed late must also leave a wholly newer ticket
		// protected during the gap between publication and confirmation.
		if p.target.same(target) {
			latest = p.latest
		}
	}
	e.mu.Unlock()
	// If confirmation already committed, order its side effects before the
	// ordinary stop or teardown. No I/O is performed under the handoff lock.
	for _, done := range wait {
		<-done
	}
	return latest
}

func (e *earlyPlexStarts) consume(ctx context.Context, h *MkvHandle) {
	e.mu.Lock()
	p := e.pending[h.path]
	if p == nil || h.openedAt.Before(p.latest) {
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
	if e.pending[h.path] != p || h.openedAt.Before(p.latest) {
		e.mu.Unlock()
		return
	}
	raw, _ := app.playbackRegistry.Load(h.path)
	ps, _ := raw.(*PlaybackState)
	_, live := app.activeHandles.Load(h)
	id, _ := tailFillTargets.Load(h.path)
	current, _ := sessions.Load(h.path)
	s, _ := current.(*TTFFSession)
	sameSession := s != nil && !s.closed.Load() && s.hash == t.file.hash && s.fileIndex == t.file.fileID && s.size == t.file.size
	if !valid || !sameSession || !live || h.released.Load() || id != t.file || ps == nil || ps.Hash != t.file.hash ||
		time.Since(p.received) >= earlyPlexLifetime || ctx.Err() != nil ||
		!p.confirm(ps, h) {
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
	ps.viewers.record(0, p.viewers.anonymousPlay, true)
	ps.viewers.departed = ps.viewers.departed || p.viewers.departed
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
