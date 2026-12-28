package daemon

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
)

var viewerCredential = regexp.MustCompile(`fl_[a-zA-Z0-9_-]{43}`)

// Only a screened display name may leave the optional User object.
// Malformed viewer metadata must not invalidate an otherwise usable session.
type dashboardPlexViewer string

func (v *dashboardPlexViewer) UnmarshalJSON(raw []byte) error {
	*v = ""
	if !dashboardPlexViewersEnabled() || len(raw) > 4096 {
		return nil
	}
	var user struct{ Title string }
	if json.Unmarshal(raw, &user) != nil {
		return nil
	}
	name := user.Title
	if len(name) > 64 || strings.TrimSpace(name) != name || viewerCredential.MatchString(name) {
		return nil
	}
	// Screen underscores as separators, but preserve the original spelling.
	text := strings.ReplaceAll(name, "_", " ")
	if !dashboardText.MatchString(text) || dashboardPrivate.MatchString(text) || privatePlayer.MatchString(text) ||
		app.controlToken != "" && strings.Contains(name, app.controlToken) {
		return nil
	}
	if cfg := gc(); cfg != nil && cfg.Plex.Token != "" && strings.Contains(name, cfg.Plex.Token) {
		return nil
	}
	*v = dashboardPlexViewer(name)
	return nil
}

// Library IDs are private lookup keys. Ignore addresses, stream keys
// and session keys entirely.
type dashboardPlexVideo struct {
	RatingKey, GrandparentRatingKey dashboardPlexID
	Type, Art, GrandparentArt       dashboardArtworkField
	Title                           string
	ViewOffset                      *int64
	Duration                        *int64
	Player                          json.RawMessage
	User                            dashboardPlexViewer
	Media                           []struct {
		ID                                      dashboardPlexID
		VideoCodec, AudioCodec, VideoResolution string
		Part                                    []struct {
			ID             dashboardPlexID
			File, Decision string
		}
	}
	TranscodeSession json.RawMessage
}

func (v dashboardPlexVideo) project() (dashboardPlexPlayback, bool) {
	var player struct{ State, Product string }
	if len(v.Player) > 0 && json.Unmarshal(v.Player, &player) != nil || player.State == "stopped" {
		return dashboardPlexPlayback{}, false
	}
	var name webhookPlayer
	_ = name.UnmarshalJSON(v.Player)
	media := v.Media[0]
	row := dashboardPlexPlayback{
		buffering:   player.State == "buffering",
		State:       dashboardPlexChoice(player.State, "playing", "paused"),
		PlayerLabel: string(name),
		ViewerLabel: string(v.User),
		Client: dashboardPlexChoice(player.Product, "Plex Web", "Plex for Android", "Plex for iOS",
			"Plex for Apple TV", "Plex for Roku", "Plex for Mac", "Plex for Windows", "Plex for Linux",
			"Plex HTPC", "Plex for Samsung", "Plex for LG", "Plex for Android (TV)"),
		Decision:   dashboardPlexChoice(media.Part[0].Decision, "directplay", "copy", "transcode"),
		VideoCodec: dashboardPlexChoice(media.VideoCodec, "h264", "hevc", "av1", "vp9", "mpeg2video", "mpeg4", "vc1"),
		AudioCodec: dashboardPlexChoice(media.AudioCodec, "aac", "ac3", "eac3", "truehd", "dca", "dts", "flac", "mp3", "opus", "pcm"),
		Resolution: dashboardPlexChoice(media.VideoResolution, "sd", "480", "576", "720", "1080", "2160", "4k", "8k"),
	}
	if v.Duration != nil && *v.Duration > 0 {
		row.DurationMS = v.Duration
	}
	if v.ViewOffset != nil && *v.ViewOffset >= 0 && (row.DurationMS == nil || *v.ViewOffset <= *row.DurationMS) {
		row.PositionMS = v.ViewOffset
	}
	if len(v.TranscodeSession) != 0 {
		row.projectStream(v.TranscodeSession)
	}
	return row, true
}

// Fixed wire codes keep the optional tuple within the summary body budget.
const (
	plexStreamUnknown = iota
	plexStreamDirect
	plexStreamCopy
	plexStreamTranscode
	plexStreamBurn
)

func plexStreamDecision(raw json.RawMessage, subtitles bool) int {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		switch value {
		case "directplay":
			return plexStreamDirect
		case "copy":
			return plexStreamCopy
		case "transcode":
			return plexStreamTranscode
		case "burn":
			if subtitles {
				return plexStreamBurn
			}
		}
	}
	return plexStreamUnknown
}

func plexStreamSpeed(raw json.RawMessage) *float64 {
	var speed *float64
	if json.Unmarshal(raw, &speed) != nil || speed == nil || *speed < 0 || *speed > 1000 {
		return nil
	}
	rounded := math.Round(*speed*1000) / 1000
	if rounded == 0 {
		// Underflow and rounding must not turn a positive speed into zero.
		mantissa, _, _ := strings.Cut(strings.ToLower(string(raw)), "e")
		if strings.ContainsAny(mantissa, "123456789") {
			return nil
		}
		return new(float64)
	}
	return &rounded
}

func (row *dashboardPlexPlayback) projectStream(raw json.RawMessage) {
	// Decode each observation independently. A malformed optional value
	// cannot remove valid playback details or substitute a measured zero.
	var fields struct {
		VideoDecision, AudioDecision, SubtitleDecision, Speed, Throttled json.RawMessage
	}
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	video := plexStreamDecision(fields.VideoDecision, false)
	audio := plexStreamDecision(fields.AudioDecision, false)
	subtitle := plexStreamDecision(fields.SubtitleDecision, true)
	speed := plexStreamSpeed(fields.Speed)
	var throttled *bool
	if json.Unmarshal(fields.Throttled, &throttled) != nil {
		throttled = nil
	}
	if video != 0 || audio != 0 || subtitle != 0 || speed != nil || throttled != nil {
		row.Stream = &[5]any{video, audio, subtitle, speed, throttled}
	}

	// Plex can label a remux as a transcoded part even when both streams
	// are copied. A partial decision cannot rule out a transcode.
	if video == plexStreamTranscode || audio == plexStreamTranscode {
		row.Decision = "transcode"
	} else if video == plexStreamCopy && audio == plexStreamCopy ||
		row.Decision != "transcode" && (video == plexStreamCopy || audio == plexStreamCopy) {
		row.Decision = "copy"
	}
}

func dashboardPlexChoice(value string, allowed ...string) string {
	for _, choice := range allowed {
		if value == choice {
			return choice
		}
	}
	return "unknown"
}
