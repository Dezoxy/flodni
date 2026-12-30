package daemon

import (
	"encoding/json"
	"net/http"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

type dashboardSummary struct {
	dashboardTrafficSummary
	PlaybackProtection *dashboardProtection      `json:"playback_protection,omitempty"`
	RollingCache       *dashboardRolling         `json:"rolling_cache,omitempty"`
	UsenetBody         *usenet.BodySummary       `json:"usenet_body,omitempty"`
	EngineHealth       *dashboardEngineHealth    `json:"engine_health,omitempty"`
	Integrity          map[string]int64          `json:"integrity,omitempty"`
	WarmupOutcomes     map[string]int64          `json:"warmup_outcomes,omitempty"`
	PlaybackHistory    *dashboardPlaybackHistory `json:"playback_history,omitempty"`
	Window             *dashboardWindow          `json:"playback_window,omitempty"`
	FailureTiming      *dashboardFailureTiming   `json:"playback_failure_timing,omitempty"`

	Cache           *dashboardCache    `json:"cache,omitempty"`
	Usenet          *dashboardUsenet   `json:"usenet,omitempty"`
	Version         string             `json:"version"`
	UptimeSeconds   int64              `json:"uptime_seconds"`
	Swarm           *dashboardSwarm    `json:"swarm"`
	Memory          dashboardMemory    `json:"memory"`
	OpenSessions    int                `json:"open_sessions"`
	SessionsVisible bool               `json:"sessions_visible"`
	Sessions        []dashboardSession `json:"sessions"`
}

type dashboardMemory struct {
	UsedBytes   int64 `json:"used_bytes"`
	ActiveBytes int64 `json:"active_bytes"`
	BudgetBytes int64 `json:"budget_bytes"`
	Entries     int   `json:"entries"`
}

type dashboardSwarm struct {
	Active     int   `json:"active"`
	Peers      int   `json:"peers"`
	Seeders    *int  `json:"seeders"`
	RateBps    int64 `json:"rate_bps"` // useful download bytes per second
	AgeSeconds int64 `json:"age_seconds"`
}

// Only the sampler may walk the engine. A missing seeder count makes the
// total unknown, even when other torrents have connected seeders.
func summarizeSwarm(sample *swarmSample) *dashboardSwarm {
	if sample == nil {
		return nil
	}
	out := &dashboardSwarm{
		Active:     len(sample.byHash),
		Seeders:    new(int),
		AgeSeconds: int64(time.Since(sample.observedAt) / time.Second),
	}
	for _, s := range sample.byHash {
		out.Peers += s.Peers
		out.RateBps += s.RateBps
		if s.Seeders == nil {
			out.Seeders = nil
		} else if out.Seeders != nil {
			*out.Seeders += *s.Seeders
		}
	}
	return out
}

func handleDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Only the gate can establish an identity. An open control port keeps
	// serving the aggregate count without disclosing individual sessions.
	id, ok := apiauth.IdentityFrom(r.Context())
	visible := ok && id.Scopes.Has(apiauth.ScopeRead)
	var protection *dashboardProtection
	var rollingCache *dashboardRolling
	var engineHealth *dashboardEngineHealth
	var history *dashboardPlaybackHistory
	var timing *dashboardFailureTiming
	var integrity, outcomes map[string]int64
	var work warmer.Stats
	if warmup.DiskWarmup != nil && addWarmer != nil {
		work = addWarmer.Stats()
	}
	if visible {
		protection, rollingCache = summarizeCachePolicy()
		integrity = summarizeIntegrity()
		if work.Fills != nil {
			outcomes = summarizeWarmupOutcomes(work)
		}
		engineHealth = processEngineHealth.snapshot(time.Now())
		history = processPlaybackHistory.Load().snapshot()
		if history != nil {
			timing = history.timing
		}
	}
	readers := windowReaders(visible)
	total, views := dashboardSessions(visible)
	used, active, entries := raCache.Stats()
	sample := swarmSnapshot.Load()
	swarm := summarizeSwarm(sample)
	if swarm != nil && swarm.AgeSeconds > 45 {
		sample = nil // keep the aggregate age, withhold stale per-session data
	}
	rows := dashboardPlayback(views, sample)
	plex := dashboardPlexRows(visible)
	plex.applyTorrents(total, views, rows)
	usenetTotal, rows := dashboardUsenetPlayback(visible, rows, plex)
	window := readers.snapshot(total+usenetTotal, rows, time.Now())
	local := summarizeUsenet()
	var body *usenet.BodySummary
	if visible && local != nil && local.Enabled && local.Ready {
		body = app.usenet.library.BodyEvidence()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dashboardSummary{
		dashboardTrafficSummary: processTraffic.snapshot(time.Now()),
		PlaybackProtection:      protection,
		RollingCache:            rollingCache,
		EngineHealth:            engineHealth,
		PlaybackHistory:         history,
		FailureTiming:           timing,
		Window:                  window,

		Integrity:      integrity,
		WarmupOutcomes: outcomes,
		Cache:          summarizeCache(warmup.Started(), work),
		Usenet:         local,
		UsenetBody:     body,
		Version:        AppVersion,
		UptimeSeconds:  int64(time.Since(startTime) / time.Second),
		Swarm:          swarm,
		Memory: dashboardMemory{
			UsedBytes: used, ActiveBytes: active,
			BudgetBytes: gc().ReadAheadBudget, Entries: entries,
		},
		OpenSessions:    total + usenetTotal,
		SessionsVisible: visible,
		Sessions:        rows,
	})
}
