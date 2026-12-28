package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Each group is optional. A missing or malformed group leaves the session
// and other groups intact. Only visible sessions reach this point.
func projectActivity(row fields, session output, secrets []string) {
	if row["activity"] != nil {
		if activity := activityProjection(object(row["activity"]), session); activity != nil {
			session["activity"] = activity
		}
	}
	if row["recent_stalls"] != nil {
		if events := stallProjection(row["recent_stalls"]); events != nil {
			session["recent_stalls"] = events
		}
	}
	if session["confirmed"] != true || session["source"] == "unknown" || plexAlias(row, "file_playback") {
		return
	}
	torrent := session["source"] == "torrent"
	// A file match cannot identify a reader. Never combine it with a
	// per-open match, webhook player fallback or artwork lookup.
	if row["file_playback"] != nil {
		if !torrent || row["plex"] != nil || plexAlias(row, "plex") ||
			plexAlias(row, "confirmed") || plexAlias(row, "source") {
			return
		}
		file := object(row["file_playback"])
		for _, key := range [...]string{"position_ms", "duration_ms", "state", "decision", "client",
			"video_codec", "audio_codec", "resolution", "viewer_label", "player_label", "torrent_shared"} {
			if plexAlias(file, key) {
				return
			}
		}
		if playback := plexProjection(file, true, secrets); playback != nil {
			delete(playback, "artwork_key")
			session["file_playback"] = playback
		}
		return
	}
	if label, ok := read[string](row["player_label"]); torrent && ok && displayable(label, 64, secrets) && !privateSession.MatchString(label) {
		session["player_label"] = label
	}
	if row["plex"] != nil && !plexAlias(row, "plex") {
		if plex := plexProjection(object(row["plex"]), torrent, secrets); plex != nil {
			session["plex"] = plex
		}
	}
}

func activityProjection(in fields, session output) output {
	out := output{}
	if !in.counts(out, "age_ms interval_ms delivery_bps average_bps", false) ||
		!in.counts(out, "buffer_seconds ram_bytes disk_bytes fetch_bytes", true) ||
		out["age_ms"].(int64) > 6000 || out["interval_ms"].(int64) < 1 || out["interval_ms"].(int64) > 6000 {
		return nil
	}
	// Core samples all three source totals together for torrents only.
	known := out["ram_bytes"] != nil
	if (out["disk_bytes"] != nil) != known || (out["fetch_bytes"] != nil) != known ||
		known && session["source"] != "torrent" {
		return nil
	}
	if out["buffer_seconds"] != nil {
		ahead, known := session["ahead_bytes"].(int64)
		average := out["average_bps"].(int64)
		if !known || average == 0 || out["delivery_bps"] == int64(0) || out["buffer_seconds"] != ahead/average {
			return nil
		}
	}
	return out
}

func stallProjection(raw json.RawMessage) []output {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	events := []output{}
	var previous int64
	for dec.More() {
		var item json.RawMessage
		if len(events) >= 8 || dec.Decode(&item) != nil {
			return nil
		}
		in, event := object(item), output{}
		// Core truncates durations just over one second to 1000 ms.
		if !in.counts(event, "age_ms duration_ms", false) || !in.flags(event, "after_seek") ||
			event["duration_ms"].(int64) < 1000 || event["age_ms"].(int64) < previous {
			return nil
		}
		previous = event["age_ms"].(int64)
		events = append(events, event)
	}
	return events
}

// Match Core's dashboard_plex_projection.go. Only the explicit "unknown"
// fallback can stand in for a value outside the supported choices.
func plexProjection(in fields, torrent bool, secrets []string) output {
	out := output{}
	choice := func(key string, allowed ...string) bool {
		value, ok := read[string](in[key])
		if !ok || value != "unknown" && !oneOf(value, allowed...) {
			return false
		}
		out[key] = value
		return true
	}
	if !in.counts(out, "position_ms duration_ms", true) ||
		!choice("state", "playing", "paused") || !choice("decision", "directplay", "copy", "transcode") ||
		!choice("client", "Plex Web", "Plex for Android", "Plex for iOS", "Plex for Apple TV", "Plex for Roku",
			"Plex for Mac", "Plex for Windows", "Plex for Linux", "Plex HTPC", "Plex for Samsung", "Plex for LG", "Plex for Android (TV)") ||
		!choice("video_codec", "h264", "hevc", "av1", "vp9", "mpeg2video", "mpeg4", "vc1") ||
		!choice("audio_codec", "aac", "ac3", "eac3", "truehd", "dca", "dts", "flac", "mp3", "opus", "pcm") ||
		!choice("resolution", "sd", "480", "576", "720", "1080", "2160", "4k", "8k") {
		return nil
	}
	if duration, known := out["duration_ms"].(int64); known {
		if duration == 0 || out["position_ms"] != nil && out["position_ms"].(int64) > duration {
			return nil
		}
	}
	if label, ok := read[string](in["player_label"]); ok && displayable(label, 64, secrets) && !privateSession.MatchString(label) {
		out["player_label"] = label
	}
	if key, ok := read[string](in["artwork_key"]); ok && validArtworkKey(key, secrets) {
		out["artwork_key"] = key
	}
	if label, ok := read[string](in["viewer_label"]); ok && safeViewerLabel(label, secrets) {
		out["viewer_label"] = label
		if shared, ok := read[bool](in["torrent_shared"]); torrent && ok && shared {
			out["torrent_shared"] = true
		}
	}
	if in["stream"] != nil && !plexAlias(in, "stream") {
		projectPlexStream(in["stream"], out)
	}
	return out
}

// object rejects repeated exact keys. A differently cased alias must not
// supply a second interpretation of the Plex match or its stream tuple.
func plexAlias(in fields, key string) bool {
	for name := range in {
		if name != key && strings.EqualFold(name, key) {
			return true
		}
	}
	return false
}

// Core rounds speed to thousandths. Accept its bounded decimal form only,
// so an out-of-range exponent cannot underflow to a measured zero.
var plexSpeed = regexp.MustCompile(`^(?:1000|(?:0|[1-9][0-9]{0,2})(?:\.[0-9]{1,3})?)$`)

func projectPlexStream(raw json.RawMessage, out output) {
	var values []json.RawMessage
	if len(raw) > 64 || json.Unmarshal(raw, &values) != nil || len(values) != 5 {
		return
	}
	names := [...]string{"video_decision", "audio_decision", "subtitle_decision"}
	choices := [...]string{"", "directplay", "copy", "transcode", "burn"}
	var codes [3]int
	for i := range codes {
		code, ok := read[int](values[i])
		if !ok || code < 0 || code >= len(choices) || code == 4 && i != 2 {
			return
		}
		codes[i] = code
	}
	speed, hasSpeed := read[float64](values[3])
	throttled, hasThrottle := read[bool](values[4])
	if string(values[3]) != "null" && (!hasSpeed || !plexSpeed.Match(values[3])) ||
		string(values[4]) != "null" && !hasThrottle {
		return
	}
	for i, code := range codes {
		if code != 0 {
			out[names[i]] = choices[code]
		}
	}
	if hasSpeed {
		out["speed"] = speed
	}
	if hasThrottle {
		out["throttled"] = throttled
	}
}

var viewerCredential = regexp.MustCompile(`fl_[a-zA-Z0-9_-]{43}`)
var privateViewer = regexp.MustCompile(`(?i)secret|token|password|passkey|bearer|api[ -]*key|^[^\pL]+$`)

func safeViewerLabel(label string, secrets []string) bool {
	if len(label) > 64 || strings.TrimSpace(label) != label || viewerCredential.MatchString(label) {
		return false
	}
	// Screen the original for credentials before treating underscores as
	// separators in the same private-text checks Core applies to names.
	for _, secret := range secrets {
		if strings.Contains(label, secret) {
			return false
		}
	}
	text := strings.ReplaceAll(label, "_", " ")
	return displayable(text, 64, nil) && !privateSession.MatchString(text) && !privateViewer.MatchString(text)
}
