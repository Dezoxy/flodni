package main

import (
	"bytes"
	"encoding/json"
	"time"
)

// Use Bridge's UTC calendar, including its partial day. If only history is
// malformed, keep the current jobs and never publish partial daily totals.
func historyProjection(in fields) output {
	today, ok := read[string](in["today"])
	anchor, err := time.Parse(time.DateOnly, today)
	if !ok || err != nil || anchor.Year() < 1 {
		return nil
	}
	out := output{"today": today, "status": "degraded", "rows": []output{}}
	status, _ := read[string](in["status"])
	if !oneOf(status, "ok", "busy", "degraded") {
		return out
	}
	rows := historyRows(in["rows"], anchor, false)
	if rows == nil || status != "ok" && len(rows) != 0 {
		return out
	}
	out["status"], out["rows"] = status, rows
	return out
}

// This optional sibling counts jobs by acceptance day, independent of events.
func submissionsProjection(in fields) output {
	today, ok := read[string](in["today"])
	anchor, err := time.Parse(time.DateOnly, today)
	if len(in) != 2 || !ok || err != nil || anchor.Year() < 1 {
		return nil
	}
	rows := historyRows(in["rows"], anchor, true)
	if rows == nil {
		return nil
	}
	return output{"today": today, "rows": rows}
}

func submissionCounts(in fields, out output) bool {
	if len(in) != 7 || !in.counts(out, "accepted pending imported failed mixed partial unknown", false) {
		return false
	}
	var total int64
	for name, n := range out {
		if name != "accepted" {
			total += n.(int64)
		}
	}
	return total > 0 && total == out["accepted"]
}

func historyRows(raw json.RawMessage, today time.Time, submissions bool) []output {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	rows := []output{}
	seen := map[[3]string]bool{}
	first, previous := today.AddDate(0, 0, -29), today
	for dec.More() {
		var item json.RawMessage
		if len(rows) >= 120 || dec.Decode(&item) != nil {
			return nil
		}
		row := object(item)
		day, _ := read[string](row["day"])
		app, _ := read[string](row["app"])
		protocol, _ := read[string](row["protocol"])
		date, err := time.Parse(time.DateOnly, day)
		key := [3]string{day, app, protocol}
		if err != nil || date.Year() < 1 || date.Before(first) || date.After(previous) || seen[key] ||
			!oneOf(app, "sonarr", "radarr") || !oneOf(protocol, "torrent", "usenet") {
			return nil
		}
		seen[key], previous = true, date
		counts := object(row["counts"])
		if len(counts) == 0 {
			return nil
		}
		values := output{}
		if submissions {
			if len(row) != 4 || !submissionCounts(counts, values) {
				return nil
			}
		} else {
			for event := range counts {
				if !historyEvent(protocol, event) || !counts.counts(values, event, false) || values[event] == int64(0) {
					return nil
				}
			}
		}
		rows = append(rows, output{"day": day, "app": app, "protocol": protocol, "counts": values})
	}
	return rows
}

// Match Bridge's DASHBOARD_EVENTS and per-protocol STATS_EVENTS. Polls
// and provider diagnostics are outside the Dashboard history contract.
func historyEvent(protocol, key string) bool {
	switch key {
	case "posts", "items", "deduplicated_posts", "deduplicated_items", "jobs", "retries",
		"saturated", "admission_failed", "staged", "interrupted",
		"client_imported_jobs", "client_failed_jobs", "client_mixed_jobs", "client_partial_jobs",
		"client_unknown_jobs", "client_unavailable_jobs", "client_overflow_jobs",
		"client_grabbed_rows", "client_imported_rows", "client_failed_rows":
		return true
	case "held", "rejected":
		return protocol == "usenet"
	case "failed":
		return protocol == "torrent"
	}
	return false
}
