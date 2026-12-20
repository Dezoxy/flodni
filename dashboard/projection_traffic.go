package main

import (
	"bytes"
	"encoding/json"
)

func projectTraffic(in fields, out output) {
	// Process counters can be available before a rate sample, or during a gap.
	counters := output{}
	if object(in["io"]).counts(counters, `torrent_bytes usenet_bytes torrent_delivery_bytes usenet_delivery_bytes
		ram_bytes disk_bytes fetch_bytes unknown_bytes downloaded_articles connected_sockets active_transfers
		usenet_disk_hits usenet_disk_misses usenet_ram_hits usenet_ram_misses usenet_served_bytes
		usenet_disk_bytes usenet_ram_bytes usenet_network_bytes`, false) {
		out["io"] = counters
	}

	sample := object(in["traffic"])
	rates := output{}
	if !sample.counts(rates, `age_ms interval_ms torrent_bps usenet_bps delivery_bps
		torrent_delivery_bps usenet_delivery_bps ram_bps disk_bps fetch_bps`, false) {
		return
	}
	// Core rounds each rate separately. Compare the newest row directly to
	// the same fields, without reconstructing totals from individual paths.
	current := [7]int64{
		rates["age_ms"].(int64), rates["interval_ms"].(int64),
		rates["torrent_bps"].(int64), rates["usenet_bps"].(int64),
		rates["delivery_bps"].(int64), rates["ram_bps"].(int64), rates["disk_bps"].(int64),
	}
	if current[0] > 6000 || current[1] < 1 || current[1] > 6000 {
		return
	}
	rows := trafficRows(sample["history"])
	if len(rows) == 0 || rows[len(rows)-1] != current {
		return
	}
	rates["history"] = rows
	out["traffic"] = rates
}

func trafficRows(raw json.RawMessage) [][7]int64 {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil
	}
	var rows [][7]int64
	// A fixed-size array would silently accept short or long rows. Pointers
	// distinguish an explicit null from a measured zero.
	var values []*int64
	for dec.More() {
		var row [7]int64
		if len(rows) >= 256 || dec.Decode(&values) != nil || len(values) != len(row) {
			return nil
		}
		for i, value := range values {
			if value == nil || *value < 0 || *value > 1<<53-1 {
				return nil
			}
			row[i] = *value
		}
		// Core retains end times for one hour. Archived windows can add a
		// final tick of up to six seconds to a span just under one minute.
		age, interval := row[0], row[1]
		if age >= 3600000 || interval < 1 || interval >= 66000 ||
			len(rows) > 0 && age+interval > rows[len(rows)-1][0] {
			return nil
		}
		rows = append(rows, row)
	}
	return rows
}
