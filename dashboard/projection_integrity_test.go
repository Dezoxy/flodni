package main

import (
	"strings"
	"testing"
)

func TestProjectionIntegrity(t *testing.T) {
	const integrity = `"integrity":{"failures":3,"repeats":2,"failures_after_completion":1,"completions_after_failure":1,"file_spans":6,"unmapped":0,"fuse_read_overlaps":1,"incomplete_scans":0,"pump_invalidations":2,"ram_chunks_dropped":9007199254740991}`
	const warm = `"warmup_outcomes":{"timeouts":1,"wake_errors":2,"lost":3,"write_failed":4,"index_mismatch":5,"no_room":6,"dropped_queue_full":7,"retries_scheduled":4,"retries_started":3,"retries_exhausted":2}`
	const both = integrity + "," + warm
	const hidden = `"sessions_visible":false,"sessions":[]`
	checkProjection(t, coreJSON, both, "")
	checkProjection(t, bridgeJSON, both, "")
	checkProjection(t, coreJSON, hidden+","+both, hidden)
	base := withFields(coreJSON, visibleEngine)
	checkProjection(t, base, strings.ReplaceAll(both, "{", `{"hash":"private","path":"private","error":"private",`), both)
	for _, bad := range []string{"-1", "null", "1.5", "9007199254740992", `"private"`, "true"} {
		checkProjection(t, base, strings.Replace(both, "9007199254740991", bad, 1), warm)
		checkProjection(t, base, strings.Replace(both, `"lost":3`, `"lost":`+bad, 1), integrity)
	}
	checkProjection(t, base, strings.Replace(both, `"failures":3,`, "", 1), warm)
	checkProjection(t, base, strings.Replace(both, `"wake_errors":2,`, "", 1), integrity)
}

func TestProjectionCachePolicy(t *testing.T) {
	const p = `"playback_protection":{"protected_bytes":7,"additional_bytes":1,"positions":2,"protected_evictions":0,"secondary_fills":9,"stops_preserved":7}`
	const s = `"rolling_cache":{"enabled":true,"ready":true,"limit_bytes":40,"file_limit_bytes":10,"write_limit_bytes_24h":160,"used_bytes":33,"pending_bytes":7,"written_bytes_24h":160,"hit_bytes":8,"misses":1,"saved_bytes":9,"skipped_bytes":2,"errors":0}`
	const both = p + "," + s
	const hidden = `"sessions_visible":false,"sessions":[]`
	checkProjection(t, coreJSON, both, "")
	checkProjection(t, coreJSON, hidden+","+both, hidden)
	checkProjection(t, bridgeJSON, both, "")
	base := withFields(coreJSON, visibleEngine)
	for _, v := range []string{"true", "false"} {
		extra := strings.Replace(s, `"ready":true`, `"ready":true,"writes_blocked":`+v, 1)
		checkProjection(t, base, extra, extra)
	}
	for _, v := range []string{"null", "1", `"private"`} {
		extra := strings.Replace(s, `"ready":true`, `"ready":true,"writes_blocked":`+v, 1)
		checkProjection(t, base, extra, "")
	}
	checkProjection(t, base, strings.Replace(s, `"ready":true`, `"ready":false,"writes_blocked":true`, 1), "")
	checkProjection(t, base, strings.ReplaceAll(both, "{", `{"by_path":{"private":1},"error":"private",`), both)
	for _, patch := range []string{`"positions":-1`, `"positions":null`, `"positions":9007199254740992`} {
		checkProjection(t, base, strings.Replace(both, `"positions":2`, patch, 1), s)
	}
	for old, bad := range map[string]string{
		`"enabled":true`: `"enabled":false`, `"pending_bytes":7`: `"pending_bytes":8`,
		`"file_limit_bytes":10`: `"file_limit_bytes":41`, `"written_bytes_24h":160`: `"written_bytes_24h":161`,
		`"errors":0`: `"errors":-1`, `"hit_bytes":8`: `"hit_bytes":"private"`,
	} {
		checkProjection(t, base, strings.Replace(both, old, bad, 1), p)
	}
}
