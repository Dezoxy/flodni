package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"flodni/internal/catalog"
	"flodni/internal/config"
)

const (
	dashboardPlexInterval = 5 * time.Second
	dashboardPlexMaxBody  = 1 << 20
	dashboardPlexMaxDepth = 32
)

// Path is the absolute virtual file, including the mount prefix. ID is
// process-local. OpenedAt (Unix nanoseconds) distinguishes a reopen that
// preserves a session ID. None of these fields belong on the wire.
type dashboardPlexOpen struct {
	Path     string
	ID       uint64
	OpenedAt int64
	row      dashboardPlexRow
}

type dashboardPlexPlayback struct {
	title         string
	observedAt    time.Time
	buffering     bool // Keep the existing public state vocabulary.
	artwork       *dashboardArtwork
	ArtworkKey    string  `json:"artwork_key,omitempty"`
	PositionMS    *int64  `json:"position_ms"`
	DurationMS    *int64  `json:"duration_ms"`
	State         string  `json:"state"`
	PlayerLabel   string  `json:"player_label,omitempty"`
	ViewerLabel   string  `json:"viewer_label,omitempty"`
	TorrentShared bool    `json:"torrent_shared,omitempty"`
	Client        string  `json:"client"`
	Decision      string  `json:"decision"`
	Stream        *[5]any `json:"stream,omitempty"`
	VideoCodec    string  `json:"video_codec"`
	AudioCodec    string  `json:"audio_codec"`
	Resolution    string  `json:"resolution"`
}

type dashboardPlexSample struct {
	at     time.Time
	config *config.Config
	rows   map[dashboardPlexOpen]dashboardPlexPlayback
	// Include observed but unmatched opens, so a scanner can be distinguished
	// from a new reader whose generation has never been polled.
	observed map[dashboardPlexOpen]bool
}

type dashboardPlexPoller struct {
	client     *http.Client
	open       func() []dashboardPlexOpen
	openWithin func(int) []dashboardPlexOpen // bounded engine-health census
	latest     atomic.Pointer[dashboardPlexSample]
	metadata   dashboardPlexMetadata // owned by the single polling goroutine
}

// open returns a complete in-memory census, including duplicate paths.
// An empty slice means idle. Nil or dashboardSessionLimit+1 means unavailable.
func newDashboardPlexPoller(open func() []dashboardPlexOpen) *dashboardPlexPoller {
	client := catalog.NewClient(2 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &dashboardPlexPoller{client: client, open: open}
}

func dashboardPlexEnabled() bool {
	return os.Getenv("FLODNI_DASHBOARD_PLEX_SESSIONS") == "1"
}

func dashboardPlexViewersEnabled() bool {
	return dashboardPlexEnabled() && os.Getenv("FLODNI_DASHBOARD_PLEX_VIEWERS") == "1"
}

// run has a single background caller. A summary request can only read a
// snapshot, never start a refresh or wait on the network.
func (p *dashboardPlexPoller) run(ctx context.Context) {
	if !dashboardPlexEnabled() {
		return
	}
	defer p.client.CloseIdleConnections()
	defer p.latest.Store(nil)
	if dashboardArtworkEnabled() {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			p.runArtwork(ctx)
		}()
		defer func() { <-stopped }()
	}
	ticker := time.NewTicker(dashboardPlexInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		p.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *dashboardPlexPoller) snapshot() map[dashboardPlexOpen]dashboardPlexPlayback {
	return p.snapshotAt(time.Now())
}

func (p *dashboardPlexPoller) snapshotAt(now time.Time) map[dashboardPlexOpen]dashboardPlexPlayback {
	return p.snapshotWithin(now, 0, nil)
}

func (p *dashboardPlexPoller) snapshotWithin(now time.Time, limit int, census map[uint64]dashboardPlexOpen) map[dashboardPlexOpen]dashboardPlexPlayback {
	sample := p.latest.Load()
	fresh := sample != nil && dashboardPlexEnabled() && sample.config == gc() && now.Sub(sample.at) < 2*dashboardPlexInterval
	if !fresh && limit == 0 {
		return nil
	}
	var open []dashboardPlexOpen
	if limit > 0 && p.openWithin != nil {
		open = p.openWithin(limit)
	} else {
		open = p.open()
	}
	// The poller clears its sample after the last close. Only a complete
	// empty census proves idle without playback evidence. Check before
	// excluding ambiguous paths, since those still have live handles.
	if !fresh {
		if open != nil && len(open) == 0 {
			return map[dashboardPlexOpen]dashboardPlexPlayback{}
		}
		return nil
	}
	readers := uniquePlexOpens(open)
	if readers == nil {
		return nil
	}
	if census != nil {
		for _, reader := range open {
			if reader.row.usenetID != 0 {
				continue
			}
			if !sample.observed[reader] || reader.ID == 0 || reader.OpenedAt <= 0 || census[reader.ID].ID != 0 {
				return nil
			}
			census[reader.ID] = reader
		}
	}
	rows := make(map[dashboardPlexOpen]dashboardPlexPlayback, len(sample.rows))
	for _, reader := range readers {
		if playback, ok := sample.rows[reader]; ok {
			if !playerLabelsEnabled() {
				playback.PlayerLabel = ""
			}
			if !dashboardPlexViewersEnabled() {
				playback.ViewerLabel = ""
			}
			if playback.artwork != nil && dashboardArtworkEnabled() {
				if image := playback.artwork.ready.Load(); image != nil {
					playback.ArtworkKey = image.key
				}
			}
			playback.observedAt = sample.at
			rows[reader] = playback
		}
	}
	return rows
}

func (p *dashboardPlexPoller) uniqueOpens() map[string]dashboardPlexOpen {
	return uniquePlexOpens(p.open())
}

func uniquePlexOpens(open []dashboardPlexOpen) map[string]dashboardPlexOpen {
	if open == nil || len(open) > dashboardSessionLimit {
		return nil
	}
	single := make(map[string]dashboardPlexOpen, len(open))
	for _, reader := range open {
		if _, ok := single[reader.Path]; ok || reader.ID == 0 || reader.OpenedAt <= 0 {
			single[reader.Path] = dashboardPlexOpen{}
		} else {
			single[reader.Path] = reader
		}
	}
	for path, reader := range single {
		if reader.ID == 0 {
			delete(single, path)
		}
	}
	return single
}

func (p *dashboardPlexPoller) refresh(ctx context.Context) {
	sample := p.poll(ctx)
	if sample == nil {
		p.metadata = dashboardPlexMetadata{}
	}
	p.latest.Store(sample)
}

func (p *dashboardPlexPoller) poll(ctx context.Context) *dashboardPlexSample {
	cfg := gc()
	if !dashboardPlexEnabled() || cfg == nil || cfg.Plex.Token == "" || cfg.FuseMountPath == "" {
		return nil
	}
	mount, err := filepath.Abs(cfg.FuseMountPath)
	if err != nil {
		return nil
	}
	base, err := url.Parse(strings.TrimSpace(cfg.Plex.URL))
	if err != nil || base.Hostname() == "" || (base.Scheme != "http" && base.Scheme != "https") ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil
	}
	open := p.open()
	readers := uniquePlexOpens(open)
	if len(readers) == 0 {
		return nil
	}
	at := time.Now()
	videos := p.fetchVideos(ctx, base.JoinPath("status/sessions"), cfg.Plex.Token)
	if len(videos) == 0 {
		return nil
	}
	idCounts := p.resolveMissingFiles(ctx, base, cfg, videos)
	matcher := subtitlePartMatcher{mount: mount, pathMap: cfg.PlexPathMap}
	rows := make(map[dashboardPlexOpen]dashboardPlexPlayback)
	// Consume the path on its first appearance, even if the entry itself
	// cannot supply playback data. A second occurrence revokes any result.
	for _, video := range videos {
		for _, media := range video.Media {
			for _, part := range media.Part {
				if ctx.Err() != nil {
					return nil
				}
				path := dashboardPlexPath(&matcher, part.File)
				reader, ok := readers[path]
				if !ok || path == "" {
					continue
				}
				ids := dashboardPlexIDs{video.RatingKey, media.ID, part.ID}
				if _, seen := rows[reader]; seen || idCounts[ids] > 1 || len(video.Media) != 1 || len(media.Part) != 1 {
					delete(rows, reader)
					delete(readers, path)
					continue
				}
				playback, valid := video.project()
				if !valid {
					delete(readers, path)
					continue
				}
				playback.title = dashboardPlexTitle(video.Title, cfg.Plex.Token)
				if dashboardArtworkEnabled() && (playback.State == "playing" || playback.State == "paused") {
					playback.artwork = p.artworkFor(cfg, base, reader, video)
				}
				rows[reader] = playback
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	observed := make(map[dashboardPlexOpen]bool, len(open))
	for _, reader := range open {
		if reader.row.usenetID == 0 {
			observed[reader] = true
		}
	}
	return &dashboardPlexSample{at: at, config: cfg, rows: rows, observed: observed}
}

func (p *dashboardPlexPoller) fetchVideos(ctx context.Context, endpoint *url.URL, token string) []dashboardPlexVideo {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", token)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, dashboardPlexMaxBody+1))
	if err != nil || len(body) > dashboardPlexMaxBody {
		return nil
	}
	var result struct {
		MediaContainer struct {
			Size      *int
			TotalSize *int
			Offset    int
			Metadata  []dashboardPlexVideo
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if !dashboardPlexUniqueKeys(dec, dashboardPlexMaxDepth) || json.Unmarshal(body, &result) != nil {
		return nil
	}
	container := result.MediaContainer
	count := len(container.Metadata)
	if count == 0 || count > dashboardSessionLimit || container.Offset != 0 ||
		container.Size == nil || *container.Size != count || container.TotalSize != nil && *container.TotalSize != count {
		return nil
	}
	budget := dashboardSessionLimit
	for _, video := range container.Metadata {
		for _, media := range video.Media {
			budget -= len(media.Part)
			if budget < 0 {
				return nil
			}
		}
	}
	return container.Metadata
}

// Reuse the subtitle migration's namespace rules without reading the stub
// or following the link. Only a configured library root permits Readlink.
func dashboardPlexPath(m *subtitlePartMatcher, path string) string {
	if len(path) > 4096 || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.Count(path, "/") > 64 {
		return ""
	}
	local, root, rel := m.translate(path)
	if _, ok := subtitleRelativePath(m.mount, local); ok {
		return local
	}
	if root == "" || rel == "." {
		return ""
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer func() { _ = dir.Close() }()
	if !subtitlePathParents(dir, rel) {
		return ""
	}
	target, err := dir.Readlink(rel)
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(target) {
		if !cleanRelativeSubtitleTarget(target) {
			return ""
		}
		target = filepath.Join(filepath.Dir(path), target)
	} else if filepath.Clean(target) != target {
		return ""
	}
	resolved, _, _ := m.translate(target)
	if _, ok := subtitleRelativePath(m.mount, resolved); !ok {
		return ""
	}
	return resolved
}

// Inspect the size-limited response before Unmarshal can silently replace
// candidates. Each object owns its own keys. Unmarshal checks trailing data.
func dashboardPlexUniqueKeys(dec *json.Decoder, depth int) bool {
	token, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}
	if depth == 0 {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		if delim == '{' {
			token, err := dec.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return false
			}
			key = dashboardPlexKey(key)
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		if !dashboardPlexUniqueKeys(dec, depth-1) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}

// Match encoding/json's Unicode case folding for all decoded fields.
// Plex also sends distinct ignored fields such as guid and Guid together.
func dashboardPlexKey(key string) string {
	for _, field := range [...]string{
		"MediaContainer", "size", "totalSize", "offset", "Metadata",
		"type", "art", "grandparentArt", "grandparentRatingKey",
		"viewOffset", "duration", "Player", "User", "state", "product", "title", "ratingKey", "id",
		"Media", "videoCodec", "audioCodec", "videoResolution", "Part", "file", "decision",
		"TranscodeSession", "videoDecision", "audioDecision", "subtitleDecision", "speed", "throttled",
	} {
		if strings.EqualFold(key, field) {
			return field
		}
	}
	return key
}
