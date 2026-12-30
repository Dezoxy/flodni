package daemon

import (
	"context"
	"os"
	"path/filepath"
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
	return ok && x.path == y.path && x.file == y.file && x.library == y.library && x.link == y.link &&
		os.SameFile(x.inode, y.inode) && x.inode.ModTime().Equal(y.inode.ModTime())
}

type earlyPlexStart struct {
	viewer   uint64
	target   earlyPlexTarget
	received time.Time
	play     bool
	done     chan struct{}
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
	now := time.Now()
	for path, p := range e.pending {
		if p.done == nil && now.Sub(p.received) >= earlyPlexLifetime {
			delete(e.pending, path)
		}
	}
	// A burst of repeated notifications must not keep an old ticket alive.
	if ctx.Err() != nil || !received.After(e.barrier) || now.Sub(received) >= earlyPlexLifetime ||
		e.pending[target.path] != nil || len(e.pending) >= earlyPlexLimit {
		e.mu.Unlock()
		return
	}
	// A normal match can win while this path is being resolved, even
	// before Open publishes the handle. Its playback state is the fence.
	if raw, ok := app.playbackRegistry.Load(target.path); ok {
		ps := raw.(*PlaybackState)
		ps.mu.RLock()
		stale := !received.After(ps.ConfirmedAt)
		ps.mu.RUnlock()
		if stale {
			e.mu.Unlock()
			return
		}
	}
	if e.pending == nil {
		e.pending = make(map[string]*earlyPlexStart)
	}
	e.pending[target.path] = &earlyPlexStart{viewer: viewer, target: target, received: received, play: play}
	e.mu.Unlock()
	// Open publishes its handle before checking pending. Check the other
	// direction too, in case the handle arrived during path resolution.
	app.activeHandles.Range(func(k, _ any) bool {
		h := k.(*MkvHandle)
		if h.path == target.path && !h.openedAt.Before(received) && h.cold == nil && !h.released.Load() {
			e.consume(ctx, h)
			return false
		}
		return true
	})
}

// Compete with offers and claims atomically, without fencing an unrelated
// file. Only a stop or teardown needs the conservative global barrier.
func (e *earlyPlexStarts) confirmMatched(path string, ps *PlaybackState, received time.Time, play bool, warming ...*nextWarmEvent) bool {
	return e.confirmViewerMatched(path, ps, received, play, 0, warming...)
}

func (e *earlyPlexStarts) confirmViewerMatched(path string, ps *PlaybackState, received time.Time, play bool, viewer uint64, warming ...*nextWarmEvent) bool {
	e.mu.Lock()
	var done chan struct{}
	if p := e.pending[path]; p != nil && !p.received.After(received) {
		done = p.done
		if done == nil {
			delete(e.pending, path)
		}
	}
	started := ps.confirmSource(received, play, false, redialGeneration(path, received, nil), viewer, warming...)
	e.mu.Unlock()
	if done != nil {
		<-done
	}
	return started
}

// Stop may reach the handler before a slower play even finishes parsing.
// Fence such in-flight starts globally, but preserve other parked viewers
// when the stop identifies a single mapped file.
func (e *earlyPlexStarts) stop(files []string, received time.Time) {
	var path, report string
	if len(files) == 1 {
		report = files[0]
		if target, ok := resolveEarlyPlex(report); ok {
			path = target.path
		}
	}
	e.cancel(path, report, received)
}

func (e *earlyPlexStarts) invalidate(path string, at time.Time) {
	e.cancel(path, "", at)
}

func (e *earlyPlexStarts) cancel(path, report string, at time.Time) {
	var wait []chan struct{}
	e.mu.Lock()
	if at.After(e.barrier) {
		e.barrier = at
	}
	for key, p := range e.pending {
		// A remapped link may now resolve to another file. Cancel both.
		sameLink := report != "" && filepath.Join(p.target.prefix, p.target.link) == report
		if p.received.After(at) || (path != "" && key != path && !sameLink) {
			continue
		}
		if p.done != nil {
			wait = append(wait, p.done)
		} else {
			delete(e.pending, key)
		}
	}
	e.mu.Unlock()
	// If confirmation already committed, order its side effects before the
	// ordinary stop or teardown. No I/O is performed under the handoff lock.
	for _, done := range wait {
		<-done
	}
}

func (e *earlyPlexStarts) consume(ctx context.Context, h *MkvHandle) {
	e.mu.Lock()
	p := e.pending[h.path]
	e.mu.Unlock()
	if p == nil || h.openedAt.Before(p.received) {
		return
	}
	t := p.target
	h.mu.Lock()
	want := readinessTarget{Hash: t.file.hash, FileIndex: t.file.fileID, Size: t.file.size}
	match := h.cold == nil && h.hash == t.file.hash && h.openHash == h.hash && h.fileID == t.file.fileID && want.matches(h.url, h.size)
	h.mu.Unlock()
	valid := match && time.Since(p.received) < earlyPlexLifetime && t.current()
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
	raw, _ := app.playbackRegistry.Load(h.path)
	ps, _ := raw.(*PlaybackState)
	_, live := app.activeHandles.Load(h)
	id, _ := tailFillTargets.Load(h.path)
	current, _ := sessions.Load(h.path)
	s, _ := current.(*TTFFSession)
	sameSession := s != nil && !s.closed.Load() && s.hash == t.file.hash && s.fileIndex == t.file.fileID && s.size == t.file.size
	if !valid || !sameSession || !live || h.released.Load() || id != t.file || ps == nil || ps.Hash != t.file.hash ||
		time.Since(p.received) >= earlyPlexLifetime || ctx.Err() != nil ||
		!ps.confirmSource(p.received, p.play, true, redialGeneration(h.path, p.received, h), p.viewer) {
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
