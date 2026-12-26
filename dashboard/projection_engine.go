package main

import (
	"bytes"
	"encoding/json"
)

func projectEngineHealth(in fields, out output) {
	sample := object(in["engine_health"])
	age, ok := read[int64](sample["age_ms"])
	if !ok || age < 0 || age > 45000 {
		return
	}
	const waits = "waiters acquired_total cancelled_total timeout_total wait_ms_total"
	data := output{"age_ms": age}
	for name, keys := range map[string]string{
		"memory": `readahead_payload_bytes readahead_active_bytes readahead_buffer_bytes
			readahead_pool_bytes readahead_copy_bytes readahead_budget_bytes
			piece_complete_bytes piece_partial_bytes piece_complete_capacity_bytes
			piece_partial_capacity_bytes piece_free_bytes piece_stranded_bytes piece_budget_bytes
			piece_pressure piece_trimmed_bytes_total warmup_write_bytes
			demand_loan_bytes pump_loan_bytes prefetch_loan_bytes`,
		"fetch":     "ahead_in_flight direct_in_flight subtitle_in_flight initial_total retry_total",
		"data_slot": waits, "wake_lifecycle": waits,
	} {
		group := output{}
		if !object(sample[name]).counts(group, keys, false) {
			return
		}
		data[name] = group
	}
	if data["memory"].(output)["piece_pressure"].(int64) > 1 {
		return
	}
	rows := engineRows(sample["history"], age)
	if rows != nil {
		data["history"] = rows
		out["engine_health"] = data
	}
}

// A null interval marks a baseline. Core also uses nulls for unavailable
// reader evidence, independently of whether it measured repair counters.
func engineRows(raw json.RawMessage, age int64) [][]*int64 {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	rows := make([][]*int64, 0)
	previous := int64(3600000)
	for dec.More() {
		var row []*int64
		if len(rows) == 60 || dec.Decode(&row) != nil || len(row) != 7 {
			return nil
		}
		for _, v := range row {
			if v != nil && (*v < 0 || *v > 1<<53-1) {
				return nil
			}
		}
		at, interval, readers, ahead, gaps := row[0], row[1], row[2], row[3], row[4]
		if at == nil || *at < age || *at >= previous || (readers == nil) != (gaps == nil) ||
			readers != nil && (*readers > 64 || *gaps > *readers) ||
			ahead != nil && (readers == nil || *readers == 0 || *ahead > 1<<30) {
			return nil
		}
		if (interval == nil) != (row[5] == nil) || (interval == nil) != (row[6] == nil) {
			return nil
		}
		if interval != nil {
			// Ages and elapsed durations are truncated separately to milliseconds.
			delta := previous - *at
			if len(rows) == 0 || *interval < 1 || delta > 90000 || delta < *interval || delta > *interval+1 {
				return nil
			}
		}
		previous = *at
		rows = append(rows, row)
	}
	return rows
}
