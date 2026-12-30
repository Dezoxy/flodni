package main

import "strings"

func (in fields) flags(out output, keys string) bool {
	for _, key := range strings.Fields(keys) {
		value, ok := read[bool](in[key])
		if !ok {
			return false
		}
		out[key] = value
	}
	return true
}

func (in fields) readiness(out output) bool {
	return in.flags(out, "enabled ready") && (out["ready"] == false || out["enabled"] == true)
}

// Require an explicit null when Core has no measurement. A measured zero
// has different meaning from unavailable storage.
func (in fields) usage(out output, key string, known bool) bool {
	return in.counts(out, key, true) && (out[key] != nil) == known
}

func cacheProjection(in fields) output {
	cache, volume := output{}, output{}
	v := object(in["volume"])
	if !in.readiness(cache) || !in.flags(cache, "degraded paused") ||
		cache["degraded"] != (cache["enabled"] == true && cache["ready"] == false) ||
		!in.usage(cache, "tracked_bytes", cache["ready"] == true) ||
		!in.counts(cache, "limit_bytes heads tails evicted_heads evicted_tails unverified_drops write_queue_drops queued warmed failed no_room", false) ||
		!v.flags(volume, "enabled startup_verified") ||
		(volume["startup_verified"] == true && volume["enabled"] == false) ||
		!v.usage(volume, "used_bytes", false) ||
		!v.counts(volume, "limit_bytes reserved_bytes refusals", false) {
		return nil
	}
	cache["volume"] = volume
	// Core samples only the filesystem verified at startup.
	fs := output{}
	if volume["startup_verified"] == true &&
		object(in["filesystem"]).counts(fs, "capacity_bytes available_bytes free_bytes age_seconds", false) &&
		fs["age_seconds"].(int64) <= 90 && fs["available_bytes"].(int64) <= fs["free_bytes"].(int64) &&
		fs["capacity_bytes"].(int64) > 0 && fs["free_bytes"].(int64) <= fs["capacity_bytes"].(int64) {
		cache["filesystem"] = fs
	}
	return cache
}

func usenetProjection(in fields) output {
	local, catalog, cache, warmup := output{}, output{}, output{}, output{}
	c, w, job := object(in["catalog"]), object(in["window_cache"]), object(in["window_warmup"])
	if !in.readiness(local) || !in.flags(local, "degraded") || !in.counts(local, "connections", false) ||
		!c.flags(catalog, "usage_known") || !c.usage(catalog, "used_bytes", catalog["usage_known"] == true) ||
		!c.counts(catalog, "limit_bytes releases invalid locked unloaded remnants", false) ||
		!w.readiness(cache) || !w.usage(cache, "used_bytes", cache["ready"] == true) ||
		!w.counts(cache, "limit_bytes hits misses writes refusals evictions corrupt", false) ||
		!job.readiness(warmup) || !job.flags(warmup, "inflight paused") ||
		!job.counts(warmup, "queued enqueued dropped completed skipped failed pauses canceled fetch_starts estimated_bytes fetched_bytes", false) {
		return nil
	}
	local["catalog"], local["window_cache"], local["window_warmup"] = catalog, cache, warmup
	return local
}

// Each optional diagnostic group stands alone, including on older Core releases.
func projectIntegrity(in fields, out output) {
	integrity, warm := output{}, output{}
	if object(in["integrity"]).counts(integrity, "failures repeats failures_after_completion completions_after_failure file_spans unmapped fuse_read_overlaps incomplete_scans pump_invalidations ram_chunks_dropped", false) {
		out["integrity"] = integrity
	}
	if object(in["warmup_outcomes"]).counts(warm, "timeouts wake_errors lost write_failed index_mismatch no_room dropped_queue_full retries_scheduled retries_started retries_exhausted", false) {
		out["warmup_outcomes"] = warm
	}
}

// projectUsenetBody accepts only a coherent window. The last verified
// completion can precede every retained outcome once the window is full.
func projectUsenetBody(in fields, out output) {
	local, ok := out["usenet"].(output)
	if !ok || local["enabled"] != true || local["ready"] != true {
		return
	}
	raw := object(in["usenet_body"])
	body := output{}
	const outcomes = "verified missing timeout canceled invalid unconfirmed"
	if len(raw) != 10 || !raw.counts(body, "samples "+outcomes, false) ||
		!raw.counts(body, "age_seconds verified_age_seconds", true) {
		return
	}
	samples := body["samples"].(int64)
	var total int64
	for _, name := range strings.Fields(outcomes) {
		total += body[name].(int64)
	}
	if samples > 64 || samples != total {
		return
	}
	latest, _ := read[string](raw["latest"])
	age, dated := body["age_seconds"].(int64)
	verifiedAge, seen := body["verified_age_seconds"].(int64)
	uptime, ok := out["uptime_seconds"].(int64)
	if !ok || age > uptime || verifiedAge > uptime {
		return
	}
	if samples == 0 {
		if latest != "none" || dated || seen {
			return
		}
	} else {
		if !oneOf(latest, strings.Fields(outcomes)...) || body[latest] == int64(0) || !dated {
			return
		}
		verified := body["verified"].(int64)
		if (verified > 0 && !seen) || (seen && verified == 0 && samples < 64) ||
			(seen && verifiedAge < age) || (latest == "verified" && verifiedAge != age) {
			return
		}
	}
	body["latest"] = latest
	out["usenet_body"] = body
}

// These groups arrived independently of the warmup cache. Reject a malformed
// sample locally and never forward maps keyed by file or reader.
func projectCachePolicy(in fields, out output) {
	p := output{}
	if object(in["playback_protection"]).counts(p, "protected_bytes additional_bytes positions protected_evictions secondary_fills stops_preserved", false) {
		out["playback_protection"] = p
	}
	source, r := object(in["rolling_cache"]), output{}
	if !source.readiness(r) || !source.counts(r, "limit_bytes file_limit_bytes write_limit_bytes_24h used_bytes pending_bytes written_bytes_24h hit_bytes misses saved_bytes skipped_bytes errors", false) {
		return
	}
	if source["writes_blocked"] != nil && (!source.flags(r, "writes_blocked") ||
		(r["writes_blocked"] == true && r["ready"] != true)) {
		return
	}
	limit, file, write := r["limit_bytes"].(int64), r["file_limit_bytes"].(int64), r["write_limit_bytes_24h"].(int64)
	if file > 0 && file <= limit && write > 0 && r["used_bytes"].(int64)+r["pending_bytes"].(int64) <= limit &&
		r["written_bytes_24h"].(int64) <= write {
		out["rolling_cache"] = r
	}
}
