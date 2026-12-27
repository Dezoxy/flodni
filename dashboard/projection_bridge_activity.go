package main

import (
	"strings"
	"time"
)

// Activity groups have different lifetimes and availability. Keep them out
// of the daily history and retain the base snapshot if one group is invalid.
func projectBridgeActivity(in fields, out output) {
	removed := object(in["removals"])
	keys := ""
	for _, key := range []string{"torrent_before_staging", "usenet_before_staging"} {
		if removed[key] != nil {
			keys += " " + key
		}
	}
	if len(removed) != 0 {
		if counts := activityCounts(removed, keys); counts != nil {
			out["removals"] = counts
		}
	}
	if counts := mountedPasses(object(in["mounted_activity"])); counts != nil {
		out["mounted_activity"] = counts
		if details := mountedDetails(object(in["mounted_details"]), counts); details != nil {
			out["mounted_details"] = details
		}
	}
	if window := admissionWindow(object(in["usenet_admission"])); window != nil {
		out["usenet_admission"] = window
	}
	if counts := admissionActivity(object(in["usenet_activity"])); counts != nil {
		out["usenet_activity"] = counts
	}
}

type processCounts map[string]int64

func activityCounts(in fields, keys string) processCounts {
	values := output{}
	if !in.counts(values, keys, false) || len(values) != len(in) {
		return nil
	}
	result := processCounts{}
	for key, value := range values {
		result[key] = value.(int64)
	}
	return result
}

// The fixed groups below contain at most nine safe integers per sum.
func (c processCounts) sum(keys string) int64 {
	var total int64
	for _, key := range strings.Fields(keys) {
		total += c[key]
	}
	return total
}

func mountedPasses(in fields) processCounts {
	const transient = "first_busy first_timeout first_unavailable"
	const first = transient + " first_sampled first_mismatch"
	const later = "followup_sampled followup_busy followup_timeout followup_unavailable followup_mismatch"
	c := activityCounts(in, "pending delayed limit delay_seconds refused followup_skipped first_attempts followup_attempts "+first+" "+later)
	// Cancelled or unfinished passes need not have a result. Only transient
	// first results can schedule a second pass, at most once.
	if c == nil || c["limit"] != 8 || c["delay_seconds"] != 60 || c["pending"] > c["limit"] ||
		c["delayed"] > min(c["pending"], 4) || c.sum(first) > c["first_attempts"] ||
		c.sum(later) > c["followup_attempts"] || c.sum("followup_attempts delayed followup_skipped") > c.sum(transient) {
		return nil
	}
	return c
}

func mountedDetails(in fields, passes processCounts) processCounts {
	const first = "first_playback_guard first_missing_header first_helper_failure"
	const later = "followup_playback_guard followup_missing_header followup_helper_failure"
	c := activityCounts(in, first+" first_discarded "+later+" followup_discarded")
	// A scheduled pass can be discarded before it starts. Only follow-ups
	// have a known upper bound, given by eligible first results.
	const used = "followup_sampled followup_busy followup_timeout followup_unavailable followup_mismatch delayed followup_skipped"
	if c == nil || c.sum(first) > passes["first_unavailable"] || c.sum(later) > passes["followup_unavailable"] ||
		c["followup_discarded"]+passes.sum(used) > passes.sum("first_busy first_timeout first_unavailable") {
		return nil
	}
	return c
}

const (
	admissionRefusals   = "admission_unavailable invalid_upload upload_busy slots_busy"
	admissionReplies    = "admission_rejected article_missing core_busy core_timeout core_failure core_malformed core_storage provider_timeout provider_other"
	admissionOperations = "staging_failure bridge_storage journal_failure worker_failure transport_failure"
	admissionEvents     = "retries refusals " + admissionRefusals + " " + admissionReplies + " " + admissionOperations
)

func admissionActivity(in fields) processCounts {
	c := activityCounts(in, "slots_active slots_peak slots_limit wait_ms wait_count probe_ms probe_count "+admissionEvents)
	// Bridge commits the wait and probe timing together. Storage failures
	// overlap staging and journal failures, never add them as another cause.
	if c == nil || c["slots_limit"] != 2 || c["slots_peak"] > c["slots_limit"] ||
		c["slots_active"] > c["slots_peak"] || c["wait_count"] != c["probe_count"] ||
		c["probe_count"] == 0 && c.sum("wait_ms probe_ms") != 0 ||
		c.sum(admissionRefusals) > c["refusals"] || c.sum(admissionReplies) > c["probe_count"] ||
		c["bridge_storage"] > c.sum("journal_failure staging_failure") {
		return nil
	}
	return c
}

// Retained counters and recent timings can survive different failures.
// Neither window can be reconciled with counters read under a separate lock.
func admissionWindow(in fields) output {
	today, _ := read[string](in["today"])
	anchor, err := time.Parse(time.DateOnly, today)
	status, _ := read[string](in["status"])
	out := output{"today": today, "status": status}
	if err != nil || anchor.Year() < 1 || len(in) != 10 || !in.counts(out, "days window samples", false) ||
		out["days"] != int64(30) || out["window"] != int64(256) {
		return nil
	}
	samples := out["samples"].(int64)
	if samples > 256 {
		return nil
	}
	for _, name := range []string{"wait", "probe"} {
		p95, p99 := name+"_p95_ms", name+"_p99_ms"
		if !in.counts(out, p95+" "+p99, samples == 0) {
			return nil
		}
		if samples == 0 {
			if out[p95] != nil || out[p99] != nil {
				return nil
			}
			continue
		}
		// Nearest rank can select the same sample for both percentiles.
		if out[p95].(int64) > out[p99].(int64) ||
			(95*samples+99)/100 == (99*samples+99)/100 && out[p95] != out[p99] {
			return nil
		}
	}
	counts := object(in["counts"])
	if status == "degraded" && counts != nil && len(counts) == 0 {
		out["counts"] = processCounts{}
		return out
	}
	c := activityCounts(counts, "new_jobs deduplicated_posts refused_retries "+admissionEvents)
	if status != "ok" || c == nil || c["refused_retries"] > c["slots_busy"] ||
		min(int64(1<<53-1), c.sum(admissionRefusals)) > c["refusals"] ||
		c["bridge_storage"] > c.sum("journal_failure staging_failure") {
		return nil
	}
	out["counts"] = c
	return out
}
