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
