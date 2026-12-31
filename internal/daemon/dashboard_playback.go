package daemon

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const dashboardSessionLimit = 64

// A separate wire type keeps paths, hashes, session IDs and free-form failure
// reasons out of the viewer, even when sessionView gains more fields.
type dashboardSession struct {
	sessionID    uint64             // private link to the current in-memory reader
	Activity     *dashboardActivity `json:"activity,omitempty"`
	RecentStalls []dashboardStall   `json:"recent_stalls,omitempty"`

	Plex         *dashboardPlexPlayback `json:"plex,omitempty"`
	FilePlayback *dashboardPlexPlayback `json:"file_playback,omitempty"`

	PlayerLabel       string `json:"player_label,omitempty"`
	Title             string `json:"title"`
	Source            string `json:"source"`
	SizeBytes         int64  `json:"size_bytes"`
	BytesServed       int64  `json:"bytes_served"`
	FirstByteMS       *int64 `json:"first_byte_ms"`
	Reads             int64  `json:"reads"`
	FailedReads       int64  `json:"failed_reads"`
	Stalls            int64  `json:"stalls"`
	StallsAfterSeek   int64  `json:"stalls_after_seek"`
	MaxStallMS        int64  `json:"max_stall_ms"`
	Confirmed         bool   `json:"confirmed"`
	SessionAgeSeconds int64  `json:"session_age_seconds"`
	AheadBytes        *int64 `json:"ahead_bytes"`
	CachedAheadBytes  *int64 `json:"cached_ahead_bytes,omitempty"`
	PlayerOffset      *int64 `json:"player_offset"`
	PumpOffset        *int64 `json:"pump_offset,omitempty"`
	FrontierOffset    *int64 `json:"frontier_offset"`
	LastReadOffset    *int64 `json:"last_read_offset"`
	LastReadEnd       *int64 `json:"last_read_end,omitempty"`
	Peers             *int   `json:"peers"`
	Seeders           *int   `json:"seeders"`
	RateBps           *int64 `json:"rate_bps"`
}

// Only accept the two stub formats produced by internal/library/naming.go.
// Never fall back to a bare filename or a parent folder. A movie can also
// have a hash prefix in place of its title when no ASCII name survived.
var (
	dashboardHash    = regexp.MustCompile(`(?i)^[0-9a-f]{40}$`)
	dashboardMovie   = regexp.MustCompile(`^(.+)_(?:1080p|2160p)(?:_(?:DV|HDR))?(?:_(?:Atmos|5\.1))?(?:_REMUX)?_([0-9a-fA-F]{8})\.mkv$`)
	dashboardEpisode = regexp.MustCompile(`^(.+_S[0-9]{2,4}E[0-9]{2,4})_([0-9a-fA-F]{8})\.mkv$`)
	dashboardText    = regexp.MustCompile(`^[\p{L}0-9 ()+'’-]+$`)
	dashboardPrivate = regexp.MustCompile(
		`(?i)[a-z0-9]{24}|[a-f0-9]{8}|[0-9]{9}|[0-9]{1,3}(?:[ -]+[0-9]{1,3}){3}|` +
			`\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|` +
			`tmdb|imdb|tvdb|tt[0-9]{7,})\b`)
)

func dashboardTitle(path, hash string) string {
	const hidden = "Hidden title"
	name := filepath.Base(path)
	if len(name) > 255 || !dashboardHash.MatchString(hash) {
		return hidden
	}
	match := dashboardEpisode.FindStringSubmatch(name)
	expected := hash[:8]
	if match == nil {
		match = dashboardMovie.FindStringSubmatch(name)
		expected = hash[len(hash)-8:]
	}
	if match == nil || !strings.EqualFold(match[2], expected) {
		return hidden
	}
	title := strings.Trim(strings.ReplaceAll(match[1], "_", " "), " ")
	if len(title) > 160 || !dashboardText.MatchString(title) || dashboardPrivate.MatchString(title) {
		return hidden
	}
	return title
}

// Filter before the existing in-memory piece and pump observations. Continue
// counting in the same registry walk, even when no more rows can be shown.
func dashboardSessions(visible bool) (int, []sessionView) {
	if !visible {
		return openSessionCount(), nil
	}
	total := 0
	views := sessionViews(time.Now(), func(*TTFFSession) bool {
		total++
		return total <= dashboardSessionLimit
	}, (*TTFFSession).fillDeliveredAhead)
	return total, views
}

func dashboardPlayback(views []sessionView, sample *swarmSample) []dashboardSession {
	owners := dashboardPlayerOwners(views)
	rows := make([]dashboardSession, 0, len(views))
	for _, v := range views {
		row := dashboardSession{
			sessionID: v.ID,
			Title:     dashboardTitle(v.Path, v.Hash), Source: "unknown",
			SizeBytes: v.Size, BytesServed: v.BytesServed, FirstByteMS: v.FirstByteMS,
			Reads: v.Reads, FailedReads: v.FailedReads, Stalls: v.Stalls,
			StallsAfterSeek: v.StallsAfterSeek, MaxStallMS: v.MaxStallMS,
			Confirmed: v.Confirmed, SessionAgeSeconds: *v.SessionAgeSeconds,
			AheadBytes: v.AheadBytes, PlayerOffset: v.PlayerOff,
			FrontierOffset: v.FrontierOffset, LastReadOffset: v.LastReadOffset,
		}
		if dashboardHash.MatchString(v.Hash) {
			row.Source = "torrent"
			row.fillActivity(v)
			row.PlayerLabel = dashboardPlayerName(v, owners)
			if pump := v.PumpOffset; pump != nil && *pump >= 0 && *pump <= v.Size {
				row.PumpOffset = pump
			}
			if start, end := v.LastReadOffset, v.LastReadEnd; start != nil && end != nil &&
				*start >= 0 && *start <= *end && *end <= v.Size {
				row.LastReadEnd = end
				row.CachedAheadBytes = v.cachedAheadBytes
			}
			if sample != nil {
				if h, ok := sample.byHash[strings.ToLower(v.Hash)]; ok {
					row.Peers, row.Seeders, row.RateBps = &h.Peers, h.Seeders, &h.RateBps
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}
