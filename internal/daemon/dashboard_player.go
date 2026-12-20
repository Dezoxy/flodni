package daemon

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"flodni/internal/apiauth"
)

const dashboardPlayerTTL = 30 * time.Minute

func playerLabelsEnabled() bool {
	return os.Getenv("FLODNI_DASHBOARD_PLAYER_LABELS") == "1"
}

// A label belongs only to one live session. Never copy it to sessionRecord,
// closedInfo, the playback database or logs.
type dashboardPlayer struct {
	mu    sync.Mutex
	at    time.Time
	name  string
	owner *PlaybackState
}

// Keep the event timestamp even after clearing: an older webhook can finish
// reading its body after a stop or a new Open on the same path.
func (s *TTFFSession) setPlayer(at time.Time, owner *PlaybackState, name string) {
	p := &s.player
	p.mu.Lock()
	defer p.mu.Unlock()
	if at.Before(p.at) || s.closed.Load() {
		return
	}
	p.at, p.owner, p.name = at, nil, ""
	if name != "" && owner != nil && s.hash == owner.Hash && dashboardHash.MatchString(s.hash) &&
		at.UnixNano() >= s.openedAt.Load() && time.Since(at) < dashboardPlayerTTL && owner.mu.TryRLock() {
		if !at.Before(owner.OpenedAt) {
			p.owner, p.name = owner, name
		}
		owner.mu.RUnlock()
	}
}

func (s *TTFFSession) expirePlayer(now time.Time) {
	p := &s.player
	p.mu.Lock()
	defer p.mu.Unlock()
	s.refreshPlayerLocked(now)
}

// A cold Open advances PlaybackState.OpenedAt immediately, while the TTFF
// session may survive unchanged until the first read. Both the sweep and
// the viewer discard evidence predating that Open. Caller holds player.mu.
func (s *TTFFSession) refreshPlayerLocked(now time.Time) bool {
	p := &s.player
	owner := p.owner
	if owner == nil {
		return false
	}
	if s.closed.Load() || now.Sub(p.at) >= dashboardPlayerTTL {
		p.owner, p.name = nil, ""
		return false
	}
	if !owner.mu.TryRLock() {
		return false
	}
	reopened := p.at.Before(owner.OpenedAt)
	live := owner.IsHealthy && !owner.IsStopped
	owner.mu.RUnlock()
	if reopened {
		p.owner, p.name = nil, ""
		return false
	}
	return live
}

var privatePlayer = regexp.MustCompile(`(?i)secret|token|password|passkey|bearer|api[ -]*key|^[^\pL]+$`)

// Optional metadata cannot cause an otherwise valid webhook to fail.
type webhookPlayer string

func (p *webhookPlayer) UnmarshalJSON(raw []byte) error {
	*p = ""
	if !playerLabelsEnabled() || len(raw) > 4096 {
		return nil
	}
	var player struct {
		Title string `json:"title"`
	}
	if json.Unmarshal(raw, &player) != nil {
		return nil
	}
	name := player.Title
	if len(name) > 64 || strings.TrimSpace(name) != name ||
		!dashboardText.MatchString(name) || dashboardPrivate.MatchString(name) || privatePlayer.MatchString(name) {
		return nil
	}
	if app.controlToken != "" && strings.Contains(name, app.controlToken) {
		return nil
	}
	if c := gc(); c != nil && c.Plex.Token != "" && strings.Contains(name, c.Plex.Token) {
		return nil
	}
	*p = webhookPlayer(name)
	return nil
}

// The normal matcher may choose the first of several entries. Only a
// single exact file match can carry a player label. Reuse its snapshot
// and path-map result without asking the filesystem to resolve it again.
func observePlayer(r *http.Request, at time.Time, match exactMatchEntry, entries []exactMatchEntry, basenames []string, name string) {
	if !playerLabelsEnabled() || match.state == nil {
		return
	}
	// A multi-part webhook may name several live sessions. Bound the
	// extra set by the registry, not the number of submitted parts.
	var candidates map[string]bool
	if len(basenames) > 1 {
		candidates = make(map[string]bool, len(entries))
		for _, e := range entries {
			candidates[filepath.Base(e.path)] = false
		}
		for _, part := range basenames {
			if _, ok := candidates[part]; ok {
				candidates[part] = true
			}
		}
	}
	base := filepath.Base(match.path)
	for _, e := range entries {
		other := filepath.Base(e.path)
		if e.path != match.path && (other == base || candidates[other]) {
			name = ""
			if v, ok := sessions.Load(e.path); ok {
				v.(*TTFFSession).setPlayer(at, nil, "")
			}
		}
	}
	if v, ok := sessions.Load(match.path); ok {
		if id, ok := apiauth.IdentityFrom(r.Context()); !ok || !id.Scopes.Has(apiauth.ScopeWebhook) {
			name = ""
		}
		v.(*TTFFSession).setPlayer(at, match.state, name)
	}
}

// Check uniqueness again at read time. Retain at most one entry per
// displayed basename. A second hit removes it for the rest of the walk.
func dashboardPlayerOwners(views []sessionView) map[string]*PlaybackState {
	if !playerLabelsEnabled() {
		return nil
	}
	owners := make(map[string]*PlaybackState)
	for _, v := range views {
		if v.Confirmed {
			owners[filepath.Base(v.Path)] = nil
		}
	}
	if len(owners) != 0 {
		app.playbackRegistry.Range(func(key, val any) bool {
			base := filepath.Base(key.(string))
			if prev, wanted := owners[base]; wanted {
				if prev != nil {
					delete(owners, base)
				} else {
					owners[base] = val.(*PlaybackState)
				}
			}
			return true
		})
	}
	return owners
}

func dashboardPlayerName(v sessionView, owners map[string]*PlaybackState) string {
	if !v.Confirmed || owners == nil {
		return ""
	}
	current, ok := sessions.Load(v.Path)
	if !ok {
		return ""
	}
	s := current.(*TTFFSession)
	if s.id != v.ID || s.hash != v.Hash {
		return ""
	}
	p := &s.player
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.refreshPlayerLocked(time.Now()) {
		return ""
	}
	// The snapshot can predate a new owner. Never erase newer evidence.
	if current, _ := app.playbackRegistry.Load(v.Path); p.owner != owners[filepath.Base(v.Path)] || current != p.owner {
		return ""
	}
	return p.name
}
