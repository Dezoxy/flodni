package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

var (
	processDashboardPlex atomic.Pointer[dashboardPlexPoller]
	plexHandleSeq        atomic.Uint64
)

// A torrent observation belongs to a physical stub and torrent. A Usenet
// row already has a unique per-open ID. Keep these private lookup keys
// separate from the FUSE generations used to validate the Plex sample.
type dashboardPlexRow struct {
	path, hash string
	usenetID   uint64
}

type dashboardPlexMatch struct {
	playback *dashboardPlexPlayback // nil allows only the single-open webhook fallback
	fileOnly bool
}

type dashboardPlexMatches map[dashboardPlexRow]dashboardPlexMatch

func runDashboardPlex(source, mount string, stop <-chan struct{}) {
	p := newDashboardPlexSource(source, mount)
	if p == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	processDashboardPlex.Store(p)
	defer processDashboardPlex.Store(nil)
	p.run(ctx)
}

// Capture the roots actually mounted at startup. The census uses only
// immutable handle fields, atomic release flags and in-memory registries.
func newDashboardPlexSource(source, mount string) *dashboardPlexPoller {
	if !dashboardPlexEnabled() || source == "" || mount == "" {
		return nil
	}
	root, err := filepath.Abs(mount)
	if err != nil {
		return nil
	}
	census := func(limit int) []dashboardPlexOpen {
		opens := []dashboardPlexOpen{} // nil is reserved for an incomplete census
		complete := true
		visited := 0
		app.activeHandles.Range(func(k, _ any) bool {
			visited++
			if limit > 0 && visited > limit {
				complete = false
				return false
			}
			h := k.(*MkvHandle)
			if h.released.Load() {
				return true
			}
			rel, ok := subtitleRelativePath(source, h.path)
			if !ok || rel == "." || filepath.Clean(h.path) != h.path {
				// An unmappable live handle makes the census incomplete.
				complete = false
				return false
			}
			opens = append(opens, dashboardPlexOpen{
				Path: filepath.Join(root, rel), ID: h.openID, OpenedAt: h.openedAt.UnixNano(),
				row: dashboardPlexRow{path: h.path, hash: h.openHash},
			})
			return len(opens) <= dashboardSessionLimit
		})
		if !complete || len(opens) > dashboardSessionLimit {
			return nil
		}
		total, views := openUsenetSessions(dashboardSessionLimit - len(opens))
		if total > len(views) {
			return nil
		}
		for _, v := range views {
			if !filepath.IsLocal(v.Path) || filepath.Clean(v.Path) != v.Path || !strings.HasPrefix(v.Path, usenetRootName+"/") {
				return nil
			}
			opens = append(opens, dashboardPlexOpen{
				Path: filepath.Join(root, v.Path), ID: v.ID, OpenedAt: v.OpenedAt,
				row: dashboardPlexRow{usenetID: v.ID},
			})
		}
		return opens
	}
	p := newDashboardPlexPoller(func() []dashboardPlexOpen { return census(0) })
	p.openWithin = census
	return p
}

func dashboardPlexRows(visible bool) dashboardPlexMatches {
	p := processDashboardPlex.Load()
	if !visible || p == nil || !dashboardPlexEnabled() {
		return nil
	}
	sample := p.freshSample(time.Now())
	rows := make(dashboardPlexMatches)
	// Recheck opens after collecting webhook labels, even without a fresh
	// poll. Only a proven single open can keep its webhook device name.
	for path, group := range plexOpenGroups(p.open()) {
		if len(group) == 1 {
			reader := group[0]
			if sample != nil && sample.ambiguous[path] && sample.observed[reader] {
				continue
			}
			var match dashboardPlexMatch
			if sample != nil {
				if playback, ok := sample.rows[reader]; ok {
					match.playback = new(sample.project(playback))
				}
			}
			rows[reader.row] = match
			continue
		}
		if sample != nil {
			if playback, ok := sample.files[path]; ok && sample.sameFileOpens(path, group) {
				rows[group[0].row] = dashboardPlexMatch{playback: new(sample.project(playback)), fileOnly: true}
			}
		}
	}
	return rows
}

// A group contains distinct opens. Equal counts and membership in the
// poll's census prove equality even if the registry traversal order changes.
func (sample *dashboardPlexSample) sameFileOpens(path string, group []dashboardPlexOpen) bool {
	count := 0
	for reader := range sample.observed {
		if reader.Path == path {
			count++
		}
	}
	if count != len(group) {
		return false
	}
	for _, reader := range group {
		if !sample.observed[reader] {
			return false
		}
	}
	return true
}

// A match only confirms the display copy. Never update TTFF, playback
// state, reader budgets or the optional webhook player label.
func (matches dashboardPlexMatches) apply(key dashboardPlexRow, row *dashboardSession) *dashboardPlexPlayback {
	match := matches[key]
	playback := match.playback
	if playback == nil {
		return nil
	}
	if match.fileOnly {
		row.FilePlayback = playback
	} else {
		row.Plex = playback
	}
	row.Confirmed = true
	if row.Title == "Hidden title" && playback.title != "" {
		row.Title = playback.title
	}
	return playback
}

// A swarm rate belongs to every open file with the same hash, including
// files without a Plex match. A truncated page can prove sharing only.
func (matches dashboardPlexMatches) applyTorrents(total int, views []sessionView, rows []dashboardSession) {
	polling := dashboardPlexEnabled()
	if len(matches) == 0 && !polling {
		return
	}
	counts := make(map[string]int)
	for i, v := range views {
		if rows[i].Source == "torrent" {
			counts[strings.ToLower(v.Hash)]++
		}
	}
	for i, v := range views {
		row := &rows[i]
		if row.Source != "torrent" {
			continue
		}
		key := dashboardPlexRow{path: v.Path, hash: v.Hash}
		if match, ok := matches[key]; polling && (!ok || match.fileOnly) {
			row.PlayerLabel = ""
		}
		playback := matches.apply(key, row)
		if playback != nil && playback.ViewerLabel != "" {
			playback.TorrentShared = counts[strings.ToLower(v.Hash)] > 1
			if !playback.TorrentShared && total > len(views) {
				row.RateBps = nil
			}
		}
	}
}

// Treat Plex titles as untrusted display text. Screen them before caching
// and never derive a title from a Plex path, release ID or filename.
func dashboardPlexTitle(title, token string) string {
	if len(title) > 160 || strings.TrimSpace(title) != title ||
		!dashboardText.MatchString(title) || dashboardPrivate.MatchString(title) || privatePlayer.MatchString(title) ||
		token != "" && strings.Contains(title, token) ||
		app.controlToken != "" && strings.Contains(title, app.controlToken) {
		return ""
	}
	return title
}
