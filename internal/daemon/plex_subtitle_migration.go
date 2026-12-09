package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"flodni/internal/catalog/mediaserver"
	"flodni/internal/config"
)

const (
	subtitlePageSize      = 100
	subtitlePageInterval  = 250 * time.Millisecond
	subtitleItemInterval  = time.Second
	subtitlePollInterval  = 10 * time.Second
	subtitleRestoreWait   = 30 * time.Second
	subtitleRetryInterval = time.Minute
	subtitleRetryPass     = 5 * time.Minute
	subtitleVerifyPolls   = 12
	subtitleBackoffAfter  = 3
	subtitleBackoff       = 30 * time.Minute
)

type subtitleSection struct {
	ID   int
	Type int
	Name string
}

type subtitleMigration struct {
	hide      bool
	path      string
	scope     string
	source    string
	mount     string
	pathMap   map[string]string
	url       string
	token     string
	sections  []subtitleSection
	logger    *slog.Logger
	isPlaying func() bool
	wait      func(context.Context, time.Duration) bool
}

func newSubtitleMigration(cfg *config.Config, state, source, mount string, hide bool, log *slog.Logger) *subtitleMigration {
	var sections []subtitleSection
	if cfg.Plex.LibraryID > 0 {
		sections = append(sections, subtitleSection{cfg.Plex.LibraryID, mediaserver.PlexMovie, "movie"})
	}
	if cfg.Plex.TVLibraryID > 0 {
		sections = append(sections, subtitleSection{cfg.Plex.TVLibraryID, mediaserver.PlexEpisode, "episode"})
	}
	// Changing the explicit maps or section ids permits a fresh discovery pass.
	// Hash the scope so the journal contains no URL or private paths.
	scope, _ := json.Marshal(struct {
		URL, Source, Mount string
		Sections           []subtitleSection
		PathMap            map[string]string
	}{cfg.Plex.URL, source, mount, sections, cfg.PlexPathMap})
	return &subtitleMigration{
		hide: hide, path: filepath.Join(state, "plex-subtitle-migration.jsonl"), scope: subtitleDigest(scope),
		source: source, mount: mount, pathMap: cfg.PlexPathMap,
		url: cfg.Plex.URL, token: cfg.Plex.Token, sections: sections, logger: log,
		isPlaying: func() bool { return confirmedPlayingSessions() > 0 }, wait: waitSubtitleMigration,
	}
}

// startSubtitleMigration runs only after FUSE mounts successfully. hide is the
// value latched by that mount. Saving config alone cannot switch the migration
// direction while the old mount still presents the opposite bytes.
func startSubtitleMigration(cfg *config.Config, state, source, mount string, hide bool, stop <-chan struct{}, log *slog.Logger) {
	if cfg.PausePlexSubtitleMigration {
		log.Info("[Plex subtitles] automatic migration paused by config")
		return
	}
	m := newSubtitleMigration(cfg, state, source, mount, hide, log)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
			cancel()
		case <-done:
		}
	}()
	go func() {
		defer close(done)
		defer cancel()
		for ctx.Err() == nil {
			err := m.run(ctx)
			if err == nil || ctx.Err() != nil {
				return
			}
			m.logger.Warn("[Plex subtitles] migration paused before retry", "reason", err.Error())
			if !m.wait(ctx, subtitleRetryPass) {
				return
			}
		}
	}()
}

func (m *subtitleMigration) run(ctx context.Context) error {
	if !m.hide {
		if _, err := os.Stat(m.path); errors.Is(err, os.ErrNotExist) {
			return nil // a first boot with the setting off does not contact Plex
		}
	}
	lock, err := subtitleJournalLock(m.path)
	if err != nil {
		return errors.New("Plex subtitle journal unavailable or already in use")
	}
	defer func() { _ = lock.Close() }()
	j, err := loadSubtitleJournal(m.path)
	if errors.Is(err, os.ErrNotExist) && !m.hide {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot load Plex subtitle journal")
	}
	if j == nil || j.header.Hide != m.hide {
		// Record a mount transition even if the integration is missing today.
		// A later disable can restore items Plex analyzed during the enabled mount.
		header := subtitleJournalHeader{Version: 1, Hide: m.hide}
		var prior map[subtitleMediaKey]subtitleEvidence
		if j != nil {
			header.Server, header.BackoffUntil = j.header.Server, j.header.BackoffUntil
			if !m.hide {
				prior = j.done
			}
			if j.pending != 0 {
				// A previous Analyze may still be running against the old view.
				settle := time.Now().Add(subtitleRestoreWait + (subtitleVerifyPolls-1)*subtitlePollInterval).Unix()
				header.BackoffUntil = max(header.BackoffUntil, settle)
				if !m.hide {
					e := j.pendingEvidence
					e.State = subtitleAmbiguous
					prior[subtitleMediaKey{j.pending, e.Media}] = e
				}
			}
		}
		j = &subtitleJournal{path: m.path, header: header, done: make(map[subtitleMediaKey]subtitleEvidence), prior: prior}
		if err := j.rewrite(); err != nil {
			return errors.New("cannot persist Plex subtitle mode")
		}
	}
	if m.url == "" || m.token == "" || len(m.sections) == 0 {
		m.logger.Info("[Plex subtitles] migration pending until Plex URL, token and section are configured", "hide_embedded_subtitles", m.hide)
		return nil
	}
	c, err := mediaserver.NewPlexAnalyzer(m.url, m.token)
	if err != nil {
		return err
	}
	identity, err := c.Identity(ctx)
	if err != nil {
		return err
	}
	server := subtitleDigest([]byte(identity))
	if j.complete && j.header.Scope == m.scope && j.header.Server == server {
		return nil
	}
	if j.header.Server != server {
		j.done, j.prior = make(map[subtitleMediaKey]subtitleEvidence), nil
		j.pending, j.pendingAccepted, j.pendingFallback = 0, false, false
		j.pendingEvidence = subtitleEvidence{}
		j.header.Unconfirmed, j.header.BackoffUntil = 0, 0
	}
	if j.header.Server != server || j.header.Scope != m.scope {
		j.complete = false
		j.header.Server, j.header.Scope = server, m.scope
		if err := j.rewrite(); err != nil {
			return errors.New("cannot persist Plex subtitle scope")
		}
	}
	matcher, err := newSubtitlePartMatcher(m.source, m.mount, m.pathMap)
	if err != nil {
		return err
	}
	defer matcher.close()
	if j.pending != 0 {
		if err := m.finishOutstanding(ctx, c, matcher, j); err != nil {
			return err
		}
	}
	candidates, examined, err := m.discover(ctx, c, matcher, j)
	if err != nil {
		return err
	}
	m.logger.Info("[Plex subtitles] inspected library paths", "hide_embedded_subtitles", m.hide,
		"examined", examined, "verified_pending", len(candidates), "previously_processed", len(j.done))
	for i, candidate := range candidates {
		if err := m.waitAfterUnconfirmed(ctx, j, len(candidates)-i); err != nil {
			return err
		}
		if !m.wait(ctx, subtitleItemInterval) {
			return ctx.Err()
		}
		if err := m.process(ctx, c, matcher, j, candidate); err != nil {
			return err
		}
		if (i+1)%100 == 0 {
			m.logProgress(j, "[Plex subtitles] migration progress", len(candidates)-i-1)
		}
	}
	if matcher.unreadable {
		return errors.New("a plex_path_map library is unreadable")
	}
	if err := j.record(0, subtitleComplete); err != nil {
		return errors.New("cannot persist Plex subtitle migration completion")
	}
	m.logProgress(j, "[Plex subtitles] migration pass complete", 0)
	return nil
}

type subtitleCandidate struct {
	Key      int64
	Section  subtitleSection
	Media    string
	Fallback bool
}

func (m *subtitleMigration) discover(ctx context.Context, c *mediaserver.PlexAnalyzer, matcher *subtitlePartMatcher, j *subtitleJournal) ([]subtitleCandidate, int, error) {
	var candidates []subtitleCandidate
	var fallback []subtitleCandidate
	seen := make(map[int64]bool)
	examined := 0
	for _, section := range m.sections {
		for offset := 0; ; {
			items, more, err := c.ListLeaves(ctx, section.ID, section.Type, offset, subtitlePageSize)
			if err != nil {
				return nil, examined, err
			}
			examined += len(items)
			if examined > subtitleItemLimit {
				return nil, examined, errors.New("Plex subtitle discovery exceeded the item limit")
			}
			for _, item := range items {
				key := item.RatingKey
				if seen[key] {
					continue
				}
				media := matcher.identity(item, section.Name)
				if media == "" {
					continue
				}
				seen[key] = true
				if j.handled(key, media) {
					continue
				}
				candidate := subtitleCandidate{Key: key, Section: section, Media: media}
				if !m.hide && j.originalTrackCount(key, media) <= 0 {
					// No embedded tracks in Plex after the mount went live
					// says nothing about the original Matroska bytes.
					candidate.Fallback = true
					fallback = append(fallback, candidate)
					continue
				}
				candidates = append(candidates, candidate)
			}
			if !more {
				break
			}
			offset += len(items)
			if !m.wait(ctx, subtitlePageInterval) {
				return nil, examined, ctx.Err()
			}
		}
	}
	return append(candidates, fallback...), examined, nil
}

func (j *subtitleJournal) handled(key int64, media string) bool {
	e, ok := j.done[subtitleMediaKey{key, media}]
	return ok && ((e.State != subtitleFailed && e.State != subtitleNoStreams) || e.Scope == j.header.Scope)
}

func (j *subtitleJournal) originalTrackCount(key int64, media string) int {
	return j.prior[subtitleMediaKey{key, media}].Baseline
}

func (m *subtitleMigration) process(ctx context.Context, c *mediaserver.PlexAnalyzer, matcher *subtitlePartMatcher, j *subtitleJournal, candidate subtitleCandidate) error {
	outcome := subtitleFailed
	for attempt := 0; attempt < 3; {
		if attempt > 0 && !m.wait(ctx, subtitleRetryInterval) {
			return ctx.Err()
		}
		// Read details after waiting. A renamed or replaced file may no longer
		// belong to Flodni by the time its original page reaches the front.
		if err := m.waitUntilIdle(ctx, c); err != nil {
			return err
		}
		item, err := c.GetLeaf(ctx, candidate.Key)
		if err == nil {
			if item.SectionID != candidate.Section.ID || matcher.identity(item, candidate.Section.Name) != candidate.Media {
				return nil
			}
			embedded := item.EmbeddedSubtitleCount()
			if m.hide && embedded == 0 {
				if item.HasStreamDetails() {
					return persistSubtitleEvidence(j, candidate.Key, subtitleEvidence{State: subtitleAbsent, Media: candidate.Media})
				}
				outcome = subtitleNoStreams
				attempt++
				continue
			}
			if !m.hide && !candidate.Fallback && item.HasStreamDetails() {
				want := j.originalTrackCount(candidate.Key, candidate.Media)
				if want > 0 && embedded >= want {
					// No Analyze was needed, so leave submission backoff unchanged.
					e := subtitleEvidence{State: subtitleVerified, Media: candidate.Media}
					if err := j.append(subtitleJournalEvent{Key: candidate.Key, subtitleEvidence: e}); err != nil {
						return errors.New("cannot persist verified Plex subtitle count")
					}
					return nil
				}
			}
			idle, err := m.idle(ctx, c)
			if err != nil {
				return err
			}
			if !idle {
				// Check the item again once the server is idle. Both the file and
				// its subtitle metadata may change while a play is underway.
				if !m.wait(ctx, subtitlePollInterval) {
					return ctx.Err()
				}
				continue
			}
			return m.submit(ctx, c, matcher, j, candidate, embedded)
		}
		outcome = subtitleFailed
		attempt++
		switch mediaserver.PlexStatus(err) {
		case http.StatusNotFound, http.StatusGone:
			return nil
		case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusInternalServerError:
			// Retry item-level metadata reads in place.
		default:
			return err // authorization, service and throttling errors pause the entire pass
		}
	}
	return persistSubtitleEvidence(j, candidate.Key, subtitleEvidence{State: outcome, Media: candidate.Media})
}

func persistSubtitleEvidence(j *subtitleJournal, key int64, evidence subtitleEvidence) error {
	if err := j.recordEvidence(key, evidence); err != nil {
		return errors.New("cannot persist Plex subtitle evidence")
	}
	return nil
}

func (m *subtitleMigration) submit(ctx context.Context, c *mediaserver.PlexAnalyzer, matcher *subtitlePartMatcher, j *subtitleJournal, candidate subtitleCandidate, baseline int) error {
	// Leave room for both the acknowledgment and outcome after the PUT.
	if len(j.done) >= subtitleItemLimit || j.bytes+512 > subtitleJournalLimit {
		return errors.New("Plex subtitle journal reached its limit")
	}
	key := candidate.Key
	e := subtitleEvidence{State: subtitleIntent, Baseline: baseline, Media: candidate.Media}
	if err := j.append(subtitleJournalEvent{Key: key, Fallback: candidate.Fallback, subtitleEvidence: e}); err != nil {
		return errors.New("cannot persist Plex subtitle analysis intent")
	}
	if m.isPlaying() {
		// Playback may have started while fsync was writing the intent.
		if err := j.record(key, subtitleDeferred); err != nil {
			return errors.New("cannot persist deferred Plex subtitle analysis")
		}
		return errors.New("playback started before Plex subtitle analysis")
	}
	err := c.Analyze(ctx, key)
	if err == nil {
		if err := j.record(key, subtitleSubmitted); err != nil {
			return errors.New("cannot persist accepted Plex subtitle analysis")
		}
	}
	switch mediaserver.PlexStatus(err) {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		// Plex positively declined this request. A future pass may safely retry.
		if err := j.record(key, subtitleDeferred); err != nil {
			return errors.New("cannot persist deferred Plex subtitle analysis")
		}
		return err
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return err // Keep the intent and pause the pass while Plex is unavailable.
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusNotFound, http.StatusGone:
		if err := j.record(key, subtitleFailed); err != nil {
			return errors.New("cannot persist rejected Plex subtitle analysis")
		}
		return nil
	default:
		// A lost response can be an accepted request. Inspect the catalog and
		// pace the attempt even when its acknowledgment never arrived.
		return m.finishOutstanding(ctx, c, matcher, j)
	}
}

func (m *subtitleMigration) waitUntilIdle(ctx context.Context, c *mediaserver.PlexAnalyzer) error {
	for ctx.Err() == nil {
		idle, err := m.idle(ctx, c)
		if err != nil || idle {
			return err
		}
		if !m.wait(ctx, subtitlePollInterval) {
			break
		}
	}
	return ctx.Err()
}

func (m *subtitleMigration) idle(ctx context.Context, c *mediaserver.PlexAnalyzer) (bool, error) {
	if m.isPlaying() {
		return false, nil
	}
	busy, err := c.Busy(ctx)
	return !busy && !m.isPlaying(), err
}

func (m *subtitleMigration) finishOutstanding(ctx context.Context, c *mediaserver.PlexAnalyzer, matcher *subtitlePartMatcher, j *subtitleJournal) error {
	key := j.pending
	outcome := subtitleAmbiguous
	if j.pendingAccepted {
		outcome = subtitleUnconfirmed
	}
	if j.pendingFallback {
		// A source that never had embedded tracks cannot demonstrate an
		// increase. Pace fallback independently of known affected items.
		if !m.wait(ctx, subtitleRestoreWait) {
			return ctx.Err()
		}
		if j.pendingAccepted {
			outcome = subtitleFallback
		}
		return m.finishOutcome(j, key, outcome)
	}
	original := j.originalTrackCount(key, j.pendingEvidence.Media)
	for poll := 0; poll < subtitleVerifyPolls; poll++ {
		delay := subtitlePollInterval
		if !m.hide && poll == 0 {
			delay = subtitleRestoreWait
		}
		if !m.wait(ctx, delay) {
			return ctx.Err()
		}
		item, err := c.GetLeaf(ctx, key)
		if err != nil {
			switch mediaserver.PlexStatus(err) {
			case http.StatusNotFound, http.StatusGone:
				// Item removed while Plex was analyzing it.
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests,
				http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				return err
			default:
				// A temporarily unreadable item's details still consume its
				// bounded verification window. Do not retry Analyze itself.
				continue
			}
			break
		}
		if identity := matcher.identity(item, item.Type); identity == "" || (j.pendingEvidence.Media != "" && j.pendingEvidence.Media != identity) {
			break
		}
		if !item.HasStreamDetails() {
			continue
		}
		embedded := item.EmbeddedSubtitleCount()
		if (m.hide && embedded == 0) || (!m.hide && original > 0 && embedded >= original) {
			outcome = subtitleVerified
			break
		}
	}
	return m.finishOutcome(j, key, outcome)
}

func (m *subtitleMigration) finishOutcome(j *subtitleJournal, key int64, outcome string) error {
	if err := j.record(key, outcome); err != nil {
		return errors.New("cannot persist Plex subtitle analysis outcome")
	}
	return nil
}

func (m *subtitleMigration) waitAfterUnconfirmed(ctx context.Context, j *subtitleJournal, pending int) error {
	if wait := time.Until(time.Unix(j.header.BackoffUntil, 0)); wait > 0 {
		m.logProgress(j, "[Plex subtitles] slowing migration after unverified analyses", pending)
		if !m.wait(ctx, min(wait, subtitleBackoff)) {
			return ctx.Err()
		}
		j.header.BackoffUntil = 0
	}
	return nil
}

func (m *subtitleMigration) logProgress(j *subtitleJournal, message string, pending int) {
	counts := make(map[string]int)
	for _, outcome := range j.done {
		counts[outcome.State]++
	}
	m.logger.Info(message, "hide_embedded_subtitles", m.hide, "remaining_candidates", pending,
		"verified", counts[subtitleVerified], "accepted_unconfirmed", counts[subtitleUnconfirmed],
		"accepted_fallback", counts[subtitleFallback], "no_embedded_tracks", counts[subtitleAbsent],
		"ambiguous_submission", counts[subtitleAmbiguous], "missing_stream_details", counts[subtitleNoStreams], "failed", counts[subtitleFailed])
}

func subtitleDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func waitSubtitleMigration(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
