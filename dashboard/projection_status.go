package main

import (
	"bytes"
	"encoding/json"
)

// Each known app has ten torrent and twelve Usenet groups. For an unknown
// app, only the unknown outcome is possible on each protocol's staged jobs.
const maxStatusGroups = 2*(10+12) + (5 + 7)

// The summary covers both journals, even when the title list is truncated.
// Omit the entire summary if any group is invalid or the totals disagree.
func statusProjection(in fields, total int64) output {
	sampled, ok := read[int64](in["sampled_at"])
	usenet, _ := read[string](in["usenet"])
	checks, valid := read[bool](in["history_checks"])
	if !ok || sampled < 1 || sampled > 253402300799 || !valid || !oneOf(usenet, "enabled", "disabled", "unavailable") {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(in["groups"]))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	groups := []output{}
	seen := map[[5]string]bool{}
	for dec.More() {
		var raw json.RawMessage
		if len(groups) >= maxStatusGroups || dec.Decode(&raw) != nil {
			return nil
		}
		row := object(raw)
		app, _ := read[string](row["app"])
		protocol, _ := read[string](row["protocol"])
		stage, _ := read[string](row["stage"])
		reason, _ := read[string](row["reason"])
		outcome, _ := read[string](row["outcome"])
		count, ok := read[int64](row["count"])
		key := [5]string{app, protocol, stage, reason, outcome}
		if !ok || count <= 0 || count > total || seen[key] || !oneOf(app, "sonarr", "radarr", "unknown") ||
			!oneOf(protocol, "torrent", "usenet") || (protocol == "usenet" && usenet != "enabled") ||
			(outcome != "unknown" && (!checks || app == "unknown" || stage != "staged" || !stagedOutcome(outcome))) ||
			!statusReason(protocol, stage, reason) {
			return nil
		}
		seen[key] = true
		total -= count
		groups = append(groups, output{"app": app, "protocol": protocol, "stage": stage,
			"reason": reason, "outcome": outcome, "count": count})
	}
	if total != 0 {
		return nil
	}
	return output{"sampled_at": sampled, "usenet": usenet, "history_checks": checks, "groups": groups}
}

func statusReason(protocol, stage, reason string) bool {
	if stage != "on_hold" {
		return oneOf(stage, "in_progress", "staged", "failed", "unknown") && reason == "none"
	}
	if protocol == "torrent" {
		return reason == "readiness"
	}
	return oneOf(reason, "temporary", "interrupted", "unknown")
}

// Each matched target needs one grab. Ignored rows can repeat for the same
// target and do not resolve it. All counts come from a single bounded page.
func importEvidence(in fields, app, outcome string) processCounts {
	c := activityCounts(in, "targets imported failed ignored")
	if c == nil || c["targets"] < 1 || c.sum("targets imported failed ignored") > 250 ||
		app == "radarr" && c["targets"] != 1 || c.sum("imported failed") > c["targets"] {
		return nil
	}
	expected := "unknown"
	switch {
	case c["imported"] == c["targets"]:
		expected = "imported"
	case c["failed"] == c["targets"]:
		expected = "failed"
	case c["imported"] > 0 && c["failed"] > 0:
		expected = "mixed"
	case c["imported"] > 0 || c["failed"] > 0:
		expected = "partial"
	}
	if expected != outcome {
		return nil
	}
	return c
}

// A client interval requires a fresh whole-job match. Keep the rest of the
// job if an older source omits the clock or any field contradicts its stage.
func importTiming(in fields, job bridgeJob) processCounts {
	keys := "admission"
	switch job.Stage {
	case "in_progress", "staged":
		keys += " staging"
	case "failed", "on_hold":
	default:
		return nil
	}
	if job.ImportEvidence != nil {
		if job.Outcome == "unknown" && in["waiting"] != nil {
			keys += " waiting"
		} else if oneOf(job.Outcome, "imported", "failed") && in["confirmation"] != nil {
			keys += " confirmation"
		}
	}
	return activityCounts(in, keys)
}
