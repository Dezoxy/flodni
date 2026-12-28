package main

import "encoding/json"

// Both optional extensions follow an already validated list in the same
// response. Reject the entire extension if alignment cannot be established.
func alignedTimes(in fields, key, list string, n int) (fields, [][]json.RawMessage) {
	raw := in[key]
	if len(raw) == 0 || len(raw) > 4096 || plexAlias(in, key) {
		return nil, nil
	}
	group := object(raw)
	schema, _ := read[int](group["schema"])
	rows, ok := read[[][]json.RawMessage](group[list])
	if schema != 1 || !ok || len(rows) != n {
		return nil, nil
	}
	for _, row := range rows {
		if row != nil && len(row) != 4 {
			return nil, nil
		}
	}
	return group, rows
}

func optionalMS(raw json.RawMessage, limit int64) (any, bool) {
	if string(raw) == "null" {
		return nil, true
	}
	n, ok := read[int64](raw)
	return n, ok && n >= 0 && n <= limit
}

func projectPlaybackWindow(in fields, sessions []output) {
	window, rows := alignedTimes(in, "playback_window", "sessions", len(sessions))
	age, valid := optionalMS(window["plex_age_ms"], 9999)
	if len(window) != 3 || !valid {
		return
	}
	timelines := make([]output, len(rows))
	for i, row := range rows {
		if row == nil {
			continue
		}
		s := sessions[i]
		plex, matched := s["plex"].(output)
		flags, ok := read[int](row[3])
		// A file observation never carries an individual reader's timing.
		// Keep unrelated timelines when only this row contradicts the match.
		if s["file_playback"] != nil && (flags != 2 || string(row[0]) != "null" ||
			string(row[1]) != "null" || string(row[2]) != "null") {
			continue
		}
		if !ok || flags < 0 || flags > 5 || flags == 3 || s["source"] == "unknown" ||
			matched && age == nil || flags&1 != 0 && plex["state"] != "unknown" ||
			flags == 2 && matched || flags&4 != 0 && s["source"] != "torrent" {
			return
		}
		t := output{"buffering": flags&1 != 0, "ambiguous": flags == 2, "plex_age_ms": nil}
		if flags&4 != 0 {
			t["shared_history"] = true
		}
		if matched {
			t["plex_age_ms"] = age
		}
		for j, key := range []string{"pending_ms", "seek_age_ms", "failure_age_ms"} {
			ms, valid := optionalMS(row[j], 60000)
			if !valid || ms != nil && (flags == 2 || key == "failure_age_ms" && s["source"] == "usenet" && s["failed_reads"] == int64(0)) {
				return
			}
			t[key] = ms
		}
		timelines[i] = t
	}
	for i, t := range timelines {
		if t != nil {
			sessions[i]["timeline"] = t
		}
	}
}

func projectFailureTiming(in fields, out output, incidents [][]any) {
	timing, rows := alignedTimes(in, "playback_failure_timing", "incidents", len(incidents))
	if len(timing) != 2 || plexAlias(in, "playback_history") {
		return
	}
	result := make([][]any, len(rows))
	for i, row := range rows {
		if row == nil {
			continue
		}
		first, ok := playCount(row[0], playStallMS)
		last, valid := playCount(row[1], playStallMS)
		phase, _ := read[string](row[2])
		recovery, known := optionalMS(row[3], 1<<53-1)
		failures := incidents[i][3].(int64)
		if !ok || !valid || !known || last < first || failures == 0 || failures == 1 && first != last ||
			recovery != nil && incidents[i][2] != "served" || !oneOf(phase, "early", "playback", "unknown", "after_seek") ||
			phase == "early" && first > 15000 || oneOf(phase, "playback", "unknown") && first < 15000 {
			return
		}
		result[i] = []any{first, last, phase, recovery}
	}
	out["playback_failure_timing"] = output{"schema": 1, "incidents": result}
}
