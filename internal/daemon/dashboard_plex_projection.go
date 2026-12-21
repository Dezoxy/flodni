package daemon

import "encoding/json"

// Library IDs are private lookup keys. Ignore users, addresses, stream keys
// and session keys entirely.
type dashboardPlexVideo struct {
	RatingKey  dashboardPlexID
	Title      string
	ViewOffset *int64
	Duration   *int64
	Player     json.RawMessage
	Media      []struct {
		ID                                      dashboardPlexID
		VideoCodec, AudioCodec, VideoResolution string
		Part                                    []struct {
			ID             dashboardPlexID
			File, Decision string
		}
	}
	TranscodeSession struct{ VideoDecision, AudioDecision string }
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
		State:       dashboardPlexChoice(player.State, "playing", "paused"),
		PlayerLabel: string(name),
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
	// Plex can label a remux as a transcoded part even when both streams
	// are copied. A partial decision cannot rule out a transcode.
	if v.TranscodeSession.VideoDecision == "copy" && v.TranscodeSession.AudioDecision == "copy" {
		row.Decision = "copy"
	}
	for _, decision := range []string{v.TranscodeSession.VideoDecision, v.TranscodeSession.AudioDecision} {
		if decision == "transcode" {
			row.Decision = decision
			break
		}
		if decision == "copy" && row.Decision != "transcode" {
			row.Decision = decision
		}
	}
	return row, true
}

func dashboardPlexChoice(value string, allowed ...string) string {
	for _, choice := range allowed {
		if value == choice {
			return choice
		}
	}
	return "unknown"
}
