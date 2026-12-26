package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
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

type dashboardPlexMatches map[dashboardPlexRow]dashboardPlexPlayback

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
	if !visible || p == nil {
		return nil
	}
	rows := make(dashboardPlexMatches)
	for handle, playback := range p.snapshot() {
		rows[handle.row] = playback
	}
	return rows
}

// A match only confirms the display copy. Never update TTFF, playback
// state, reader budgets or the optional webhook player label.
func (matches dashboardPlexMatches) apply(key dashboardPlexRow, row *dashboardSession) {
	if playback, ok := matches[key]; ok {
		row.Plex = &playback
		row.Confirmed = true
		if row.Title == "Hidden title" && playback.title != "" {
			row.Title = playback.title
		}
	}
}

// A swarm rate belongs to every open file with the same hash, including
// files without a Plex match. A truncated page can prove sharing only.
func (matches dashboardPlexMatches) applyTorrents(total int, views []sessionView, rows []dashboardSession) {
	if len(matches) == 0 {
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
		matches.apply(dashboardPlexRow{path: v.Path, hash: v.Hash}, row)
		if row.Plex != nil && row.Plex.ViewerLabel != "" {
			row.Plex.TorrentShared = counts[strings.ToLower(v.Hash)] > 1
			if !row.Plex.TorrentShared && total > len(views) {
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
