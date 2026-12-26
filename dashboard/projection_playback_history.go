package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"time"
)

var historyRelease = regexp.MustCompile(`^(?:dev|v` + releaseMonth + `(?:0|[1-9][0-9]{0,9}))$`)

// Schema 1 daily counters, following the day and release columns.
const (
	playAttempts = iota
	playStartsFailed
	playInterrupted
	playServed
	playShort
	playRecovered
	playEligible
	playStalled
	playFailedReads
	playStalls
	playStallMS
)

type dayCounts [11]int64

func (n dayCounts) valid() bool {
	failures := n[playStartsFailed] + n[playInterrupted] + n[playRecovered]
	return n[playAttempts] > 0 &&
		n[playAttempts] == n[playStartsFailed]+n[playInterrupted]+n[playServed]+n[playShort] &&
		n[playRecovered] <= n[playServed] && failures <= n[playFailedReads] &&
		(failures == 0) == (n[playFailedReads] == 0) &&
		n[playEligible] <= n[playAttempts] && n[playStalled] <= n[playEligible] &&
		n[playStalled] <= n[playStalls] && (n[playStalled] == 0) == (n[playStalls] == 0) &&
		(n[playStalls] != 0 || n[playStallMS] == 0)
}

// Reject long arrays before allocating or decoding the rest. The enclosing
// snapshot has already passed json.Valid and the response size limit.
func playTuples(raw json.RawMessage, limit, width int) [][]json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	rows := [][]json.RawMessage{}
	for dec.More() {
		start, err := dec.Token()
		if len(rows) == limit || err != nil || start != json.Delim('[') {
			return nil
		}
		row := make([]json.RawMessage, width)
		for i := range row {
			if !dec.More() || dec.Decode(&row[i]) != nil {
				return nil
			}
		}
		if end, err := dec.Token(); err != nil || end != json.Delim(']') {
			return nil
		}
		rows = append(rows, row)
	}
	return rows
}

func playCount(raw json.RawMessage, index int) (int64, bool) {
	n, ok := read[int64](raw)
	if index == playStallMS {
		return n, ok && n >= 0 && n <= 1<<53-1
	}
	return n, ok && n >= 0 && n <= 1<<32-1
}

// Each incident consumes one observation in its own day and release. A
// repeated minute or even an identical anonymous tuple can be legitimate.
func (remaining *dayCounts) incident(row []json.RawMessage) ([]any, bool) {
	outcome, _ := read[string](row[2])
	failed, ok := playCount(row[3], playFailedReads)
	if !ok {
		return nil, false
	}
	record := dayCounts{playAttempts: 1, playFailedReads: failed}
	switch outcome {
	case "failed_start":
		record[playStartsFailed] = 1
	case "interrupted":
		record[playInterrupted] = 1
	case "served":
		record[playServed] = 1
		if failed > 0 {
			record[playRecovered] = 1
		}
	case "short":
		record[playShort] = 1
	default:
		return nil, false
	}
	result := []any{outcome, failed, nil, nil}
	if string(row[4]) != "null" || string(row[5]) != "null" {
		stalls, ok := playCount(row[4], playStalls)
		ms, valid := playCount(row[5], playStallMS)
		if !ok || !valid {
			return nil, false
		}
		record[playEligible], record[playStalls], record[playStallMS] = 1, stalls, ms
		if stalls > 0 {
			record[playStalled] = 1
		}
		result[2], result[3] = stalls, ms
	}
	if !record.valid() || failed+record[playStalls] == 0 {
		return nil, false
	}
	for i, n := range record {
		if n > remaining[i] {
			return nil, false
		}
		remaining[i] -= n
	}
	return result, true
}

func playbackHistoryProjection(in fields) output {
	schema, _ := read[int](in["schema"])
	today, _ := read[string](in["today"])
	anchor, err := time.Parse(time.DateOnly, today)
	degraded, ok := read[bool](in["degraded"])
	truncated, valid := read[bool](in["truncated"])
	if len(in) != 6 || schema != 1 || err != nil || anchor.Year() < 1 || !ok || !valid {
		return nil
	}
	days := playTuples(in["daily"], 40, 13)
	incidents := playTuples(in["incidents"], 32, 6)
	if days == nil || incidents == nil {
		return nil
	}
	first := anchor.AddDate(0, 0, -29)
	daily, recent := [][]any{}, [][]any{}
	remaining := map[string]*dayCounts{}
	previous := ""
	for _, row := range days {
		day, _ := read[string](row[0])
		release, _ := read[string](row[1])
		date, err := time.Parse(time.DateOnly, day)
		key := day + release
		if err != nil || date.Year() < 1 || date.Before(first) || date.After(anchor) ||
			!historyRelease.MatchString(release) || key <= previous {
			return nil
		}
		counts := dayCounts{}
		values := []any{day, release}
		for i, raw := range row[2:] {
			n, ok := playCount(raw, i)
			if !ok {
				return nil
			}
			counts[i] = n
			values = append(values, n)
		}
		if !counts.valid() {
			return nil
		}
		previous, remaining[key] = key, &counts
		daily = append(daily, values)
	}
	previous = ""
	for _, row := range incidents {
		minute, _ := read[string](row[0])
		release, _ := read[string](row[1])
		when, err := time.Parse("2006-01-02T15:04Z", minute)
		if err != nil || minute != when.Format("2006-01-02T15:04Z") || minute < previous {
			return nil
		}
		counts := remaining[when.Format(time.DateOnly)+release]
		if counts == nil {
			return nil
		}
		fields, ok := counts.incident(row)
		if !ok {
			return nil
		}
		previous = minute
		recent = append(recent, append([]any{minute, release}, fields...))
	}
	for _, rest := range remaining {
		// Even a clipped history must leave possible plays after all the
		// retained incidents are accounted for. A complete one leaves
		// only plays without failed reads or stalls.
		if *rest != (dayCounts{}) && !rest.valid() {
			return nil
		}
		if !truncated && !degraded && (rest[playFailedReads] != 0 || rest[playStalls] != 0) {
			return nil
		}
	}
	return output{"schema": schema, "today": today, "degraded": degraded, "truncated": truncated,
		"daily": daily, "incidents": recent}
}
