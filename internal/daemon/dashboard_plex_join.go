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
	return newDashboardPlexPoller(func() []dashboardPlexOpen {
		var opens []dashboardPlexOpen
		complete := true
		app.activeHandles.Range(func(k, _ any) bool {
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
	})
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
