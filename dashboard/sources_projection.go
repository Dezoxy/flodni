package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const releaseMonth = `[0-9]{4}\.(?:[1-9]|1[0-2])\.`

var (
	releaseVersion = regexp.MustCompile(`^` + releaseMonth + `[0-9]{1,10}$`)
	coreReleaseTag = regexp.MustCompile(`^core-v` + releaseMonth + `(?:0|[1-9][0-9]{0,9})$`)
	devBuild       = regexp.MustCompile(`^dev-[a-f0-9]{40}$`)
	titleChars     = regexp.MustCompile(`^[\pL\pN ()+\[\]'’-]+$`)
	privateTitle   = regexp.MustCompile(
		`(?i)[a-z0-9]{24}|[a-f0-9]{16}|\b[a-f0-9]{8,}\b|\d{9}|\d{1,3}(?:[ -]+\d{1,3}){3}|` +
			`\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|` +
			`tmdb|imdb|tvdb|tt[0-9]{7,})\b`)
	// Core disallows even embedded hash fragments. Bridge permits multi-episode tags.
	privateSession = regexp.MustCompile(`[^\pL0-9 ()+'’-]|(?i)[a-f0-9]{8}`)
)

func displayable(text string, limit int, secrets []string) bool {
	if len(text) > limit || strings.TrimSpace(text) == "" || !titleChars.MatchString(text) || privateTitle.MatchString(text) {
		return false
	}
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			return false
		}
	}
	return true
}

func safeTitle(title string, secrets []string) string {
	if !displayable(title, 160, secrets) {
		return "Hidden title"
	}
	return title
}

// Decode exact keys once per object. A duplicate cannot replace a required
// field. Unknown fields are left out of the separately constructed output.
type fields map[string]json.RawMessage
type output map[string]any

func object(raw json.RawMessage) fields {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	out := fields{}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		var value json.RawMessage
		if err != nil || !ok || out[name] != nil || dec.Decode(&value) != nil {
			return nil
		}
		out[name] = value
	}
	return out
}

func read[T any](raw json.RawMessage) (T, bool) {
	var value T
	ok := len(raw) != 0 && string(raw) != "null" && json.Unmarshal(raw, &value) == nil
	return value, ok
}

func (in fields) counts(out output, keys string, nullable bool) bool {
	for _, key := range strings.Fields(keys) {
		if nullable && string(in[key]) == "null" {
			out[key] = nil
			continue
		}
		n, ok := read[int64](in[key])
		if !ok || n < 0 || n > 1<<53-1 {
			return false
		}
		out[key] = n
	}
	return true
}

func project(raw []byte, bridge bool, secrets []string) ([]byte, bool) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, false
	}
	in := object(raw)
	version, ok := read[string](in["version"])
	if !ok {
		return nil, false
	}
	if !bridge {
		switch {
		case devBuild.MatchString(version):
			version = "dev"
		case coreReleaseTag.MatchString(version):
			// Existing viewers expect the Core binary version, even for a Git tag.
			version = strings.TrimPrefix(version, "core-")
		}
	}
	out := output{"version": version}
	if bridge {
		if !releaseVersion.MatchString(version) || !bridgeFields(in, out, secrets) {
			return nil, false
		}
	} else {
		if version != "dev" && !releaseVersion.MatchString(strings.TrimPrefix(version, "v")) {
			return nil, false
		}
		if !coreFields(in, out, secrets) {
			return nil, false
		}
	}
	body, err := json.Marshal(out)
	return body, err == nil
}

func coreFields(in fields, out output, secrets []string) bool {
	memory := output{}
	if !in.counts(out, "uptime_seconds open_sessions", false) ||
		!object(in["memory"]).counts(memory, "used_bytes active_bytes budget_bytes entries", false) {
		return false
	}
	out["memory"] = memory
	out["swarm"] = nil
	if string(in["swarm"]) != "null" {
		swarm := object(in["swarm"])
		data := output{}
		if !swarm.counts(data, "active peers rate_bps age_seconds", false) || !swarm.counts(data, "seeders", true) {
			return false
		}
		out["swarm"] = data
	}
	projectTraffic(in, out)
	if cache := cacheProjection(object(in["cache"])); cache != nil {
		out["cache"] = cache
	}
	if usenet := usenetProjection(object(in["usenet"])); usenet != nil {
		out["usenet"] = usenet
	}
	if in["sessions"] == nil && in["sessions_visible"] == nil {
		return true
	}
	visible, ok := read[bool](in["sessions_visible"])
	rows, valid := read[[]json.RawMessage](in["sessions"])
	if !ok || !valid || len(rows) > 64 || int64(len(rows)) > out["open_sessions"].(int64) || (!visible && len(rows) > 0) {
		return false
	}
	sessions := make([]output, len(rows))
	for i, raw := range rows {
		row := object(raw)
		title, hasTitle := read[string](row["title"])
		source, _ := read[string](row["source"])
		confirmed, hasConfirmed := read[bool](row["confirmed"])
		if privateSession.MatchString(title) {
			title = "Hidden title"
		}
		data := output{"title": safeTitle(title, secrets), "source": source, "confirmed": confirmed}
		if !hasTitle || !hasConfirmed || !oneOf(source, "torrent", "usenet", "unknown") ||
			!row.counts(data, "size_bytes bytes_served reads failed_reads stalls stalls_after_seek max_stall_ms session_age_seconds", false) ||
			!row.counts(data, "first_byte_ms ahead_bytes player_offset frontier_offset last_read_offset peers seeders rate_bps", true) {
			return false
		}
		if visible && source == "torrent" {
			size := data["size_bytes"].(int64)
			if pump, ok := read[int64](row["pump_offset"]); ok && pump >= 0 && pump <= size {
				data["pump_offset"] = pump
			}
			start, hasStart := data["last_read_offset"].(int64)
			if end, valid := read[int64](row["last_read_end"]); hasStart && valid && start <= end && end <= size {
				data["last_read_end"] = end
				if cached, ok := read[int64](row["cached_ahead_bytes"]); ok && start < end &&
					data["ahead_bytes"] == nil && data["frontier_offset"] == nil &&
					cached > 0 && cached <= min(size-end, 1<<30) {
					data["cached_ahead_bytes"] = cached
				}
			}
		}
		projectActivity(row, data, secrets)
		sessions[i] = data
	}
	if visible {
		aliased := plexAlias(in, "sessions") || plexAlias(in, "sessions_visible") || plexAlias(in, "open_sessions")
		if int64(len(sessions)) == out["open_sessions"].(int64) && !aliased {
			projectPlaybackWindow(in, sessions)
		}
		// The window is optional, but when supplied it must independently
		// confirm duplicate opens on this exact row.
		if aliased || in["playback_window"] != nil || plexAlias(in, "playback_window") {
			for _, session := range sessions {
				timeline, _ := session["timeline"].(output)
				if timeline["ambiguous"] == true {
					// Older Core versions can retain a previous webhook device.
					delete(session, "player_label")
				} else {
					delete(session, "file_playback")
				}
			}
		}
		projectEngineHealth(in, out)
		projectIntegrity(in, out)
		projectCachePolicy(in, out)
		projectUsenetBody(in, out)
	}
	out["sessions_visible"], out["sessions"] = visible, sessions
	if visible {
		if history := playbackHistoryProjection(object(in["playback_history"])); history != nil {
			out["playback_history"] = history
			projectFailureTiming(in, out, history["incidents"].([][]any))
		}
	}
	return true
}

func oneOf(value string, choices ...string) bool { return slices.Contains(choices, value) }

// Output only. Keep the exact-key and duplicate checks in object on input.
type bridgeJob struct {
	AgeSeconds     *int64        `json:"age_seconds,omitempty"`
	App            string        `json:"app"`
	Attempt        string        `json:"attempt,omitempty"`
	Detail         string        `json:"detail"`
	ImportEvidence processCounts `json:"import_evidence,omitempty"`
	Outcome        string        `json:"outcome"`
	Protocol       string        `json:"protocol"`
	QueueReason    string        `json:"queue_reason,omitempty"`
	Reason         string        `json:"reason"`
	Stage          string        `json:"stage"`
	TimingMS       processCounts `json:"timing_ms,omitempty"`
	Title          string        `json:"title"`
}

func bridgeFields(in fields, out output, secrets []string) bool {
	truncated, ok := read[bool](in["truncated"])
	rows, valid := read[[]json.RawMessage](in["jobs"])
	if !ok || !valid || !in.counts(out, "total_jobs", false) {
		return false
	}
	total := out["total_jobs"].(int64)
	if truncated != (total > 200) || int64(len(rows)) != min(total, 200) {
		return false
	}
	jobs, valid := projectJobs(rows, secrets)
	if !valid {
		return false
	}
	out["jobs"], out["truncated"] = jobs, truncated
	if status := statusProjection(object(in["status"]), total); status != nil {
		out["status"] = status
	}
	if history := historyProjection(object(in["history"])); history != nil {
		out["history"] = history
	}
	if submissions := submissionsProjection(object(in["submissions"])); submissions != nil {
		out["submissions"] = submissions
	}
	projectBridgeActivity(in, out)
	return true
}

// An attempt is a random equality marker, never a title or a journal ID.
func importAttempt(row fields, secrets []string) string {
	tag, ok := read[string](row["attempt"])
	if !ok || !importBatch.MatchString(tag) {
		return ""
	}
	for key := range row {
		if key != "attempt" && strings.EqualFold(key, "attempt") {
			return ""
		}
	}
	for _, secret := range secrets {
		if strings.Contains(tag, secret) {
			return ""
		}
	}
	return tag
}

func projectJobs(rows []json.RawMessage, secrets []string) ([]bridgeJob, bool) {
	jobs := make([]bridgeJob, len(rows))
	for i, raw := range rows {
		row := object(raw)
		job := map[string]string{}
		for _, key := range []string{"app", "protocol", "title", "stage", "outcome", "reason", "detail"} {
			value, ok := read[string](row[key])
			if !ok {
				return nil, false
			}
			job[key] = value
		}
		if !validJob(job) {
			return nil, false
		}
		// Bridge keeps the legacy unknown stage for older Dashboard readers.
		if held, _ := read[bool](row["readiness_hold"]); held && job["protocol"] == "torrent" && job["stage"] == "unknown" {
			job["stage"], job["reason"] = "on_hold", "readiness"
		}
		projected := bridgeJob{
			App: job["app"], Protocol: job["protocol"], Title: safeTitle(job["title"], secrets),
			Stage: job["stage"], Outcome: job["outcome"], Reason: job["reason"], Detail: job["detail"],
		}
		if projected.Title != "Hidden title" && projected.Stage != "unknown" {
			projected.Attempt = importAttempt(row, secrets)
		}
		if age, valid := read[int64](row["age_seconds"]); valid && age >= 0 && age < 253402300800 {
			projected.AgeSeconds = new(age)
		}
		if evidence := row["import_evidence"]; projected.Stage == "staged" && evidence != nil {
			projected.ImportEvidence = importEvidence(object(evidence), projected.App, projected.Outcome)
			if projected.ImportEvidence != nil && projected.Outcome == "unknown" {
				if reason, ok := read[string](row["queue_reason"]); ok && oneOf(reason, "import_blocked", "import_pending") {
					projected.QueueReason = reason
				}
			}
		}
		if timing := row["timing_ms"]; timing != nil {
			projected.TimingMS = importTiming(object(timing), projected)
		}
		jobs[i] = projected
	}
	return jobs, true
}

func stagedOutcome(outcome string) bool {
	return oneOf(outcome, "imported", "failed", "mixed", "partial", "unknown", "unavailable")
}

func validJob(job map[string]string) bool {
	stage, reason, detail := job["stage"], job["reason"], job["detail"]
	if !oneOf(job["app"], "sonarr", "radarr") || !oneOf(job["protocol"], "torrent", "usenet") {
		return false
	}
	if stage != "staged" && job["outcome"] != "unknown" {
		return false
	}
	if stage == "failed" && job["protocol"] == "usenet" && reason == "rejected" {
		return validDetail(detail)
	}
	if detail != "" {
		return false
	}
	switch stage {
	case "in_progress":
		return reason == "none"
	case "staged":
		return reason == "none" && stagedOutcome(job["outcome"])
	case "on_hold":
		return job["protocol"] == "usenet" && oneOf(reason, "temporary", "interrupted", "unknown")
	case "failed", "unknown":
		return reason == "unknown"
	default:
		return false
	}
}

// Keep paired details aligned with Bridge's NZB_REJECTIONS and NZB_DETAILS.
func validDetail(detail string) bool {
	switch detail {
	case "", "nzb_body_unreadable", "nzb_invalid", "nzb_segment_gap", "manifest_layout", "nzb_too_large",
		"nzb_subject_unsupported", "nzb_no_supported_video", "nzb_password_layout", "nzb_mixed_layout",
		"nzb_archive_volumes", "boundary_geometry", "boundary_video_signature", "plaintext_video_unverified",
		"archive_header", "archive_member", "archive_compression", "archive_span", "archive_tail",
		"archive_encryption", "archive_password_unavailable", "archive_password_unverified", "archive_kdf_limit",
		"article_missing", "archive_header.signature", "archive_header.truncated", "archive_header.checksum",
		"archive_header.unsupported_flags", "archive_header.volume_mismatch", "nzb_no_supported_video.samples_only",
		"nzb_no_supported_video.sidecars_only", "nzb_no_supported_video.unknown_suffix", "nzb_no_supported_video.opaque_or_ambiguous":
		return true
	}
	return false
}
