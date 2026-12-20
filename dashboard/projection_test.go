package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const cacheDTO = `{
	"enabled":true,"ready":true,"degraded":false,"tracked_bytes":0,"limit_bytes":1048576,
	"heads":3,"tails":2,"evicted_heads":4,"evicted_tails":5,"unverified_drops":6,
	"write_queue_drops":7,"queued":8,"paused":true,"warmed":9,"failed":10,"no_room":11,
	"volume":{"enabled":true,"startup_verified":true,"used_bytes":null,
	"limit_bytes":2097152,"reserved_bytes":1024,"refusals":12}}`

const usenetDTO = `{
	"enabled":true,"ready":true,"degraded":true,"connections":8,
	"catalog":{"usage_known":false,"used_bytes":null,"limit_bytes":1048576,
	"releases":10,"invalid":1,"locked":2,"unloaded":3,"remnants":4},
	"window_cache":{"enabled":true,"ready":true,"used_bytes":0,"limit_bytes":8388608,
	"hits":123,"misses":2,"writes":3,"refusals":4,"evictions":5,"corrupt":6},
	"window_warmup":{"enabled":true,"ready":true,"queued":1,"inflight":false,"paused":true,
	"enqueued":2,"dropped":3,"completed":4,"skipped":5,"failed":6,"pauses":7,"canceled":8,
	"fetch_starts":9,"estimated_bytes":10000,"fetched_bytes":9007199254740991}}`

func withFields(base, extra string) string {
	if extra == "" {
		return base
	}
	return strings.TrimSuffix(base, "}") + "," + extra + "}"
}

// Compare the entire projected response, including the original jobs or Core
// fields. Do not print a raw body on failure.
func checkProjection(t *testing.T, base, extra, want string) {
	t.Helper()
	got, ok := project([]byte(withFields(base, extra)), base == bridgeJSON, nil)
	if !ok {
		t.Fatal("optional field broke the base snapshot")
	}
	decode := func(data []byte) any {
		t.Helper()
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		var result any
		if err := d.Decode(&result); err != nil {
			t.Fatal("invalid fixture or output")
		}
		return result
	}
	if !reflect.DeepEqual(decode(got), decode([]byte(withFields(base, want)))) {
		t.Error("unexpected projected fields")
	}
}

func TestProjectionStorage(t *testing.T) {
	const cache = `"cache":` + cacheDTO
	const news = `"usenet":` + usenetDTO
	const sessions = `"sessions_visible":false,"sessions":[]`
	const all = cache + "," + news + "," + sessions
	unavailable := strings.NewReplacer(`"ready":true`, `"ready":false`, `"degraded":false`, `"degraded":true`,
		`"tracked_bytes":0`, `"tracked_bytes":null`).Replace(cache)
	known := strings.Replace(news, `"usage_known":false,"used_bytes":null`, `"usage_known":true,"used_bytes":0`, 1)
	noWindows := strings.Replace(news, `"ready":true,"used_bytes":0`, `"ready":false,"used_bytes":null`, 1)
	noWindows = strings.Replace(noWindows, `"ready":true,"queued"`, `"ready":false,"queued"`, 1)
	for _, extra := range []string{"", cache, news, all, unavailable, known, noWindows} {
		checkProjection(t, coreJSON, extra, extra)
	}
	checkProjection(t, coreJSON, strings.ReplaceAll(all, "{", `{"detail":"private",`), all)
}

func TestProjectionDisabledStorage(t *testing.T) {
	const disabled = `"cache":{
		"enabled":false,"ready":false,"degraded":false,"tracked_bytes":null,"limit_bytes":0,
		"heads":0,"tails":0,"evicted_heads":0,"evicted_tails":0,"unverified_drops":0,
		"write_queue_drops":0,"queued":0,"paused":false,"warmed":0,"failed":0,"no_room":0,
		"volume":{"enabled":false,"startup_verified":false,"used_bytes":null,
		"limit_bytes":0,"reserved_bytes":0,"refusals":0}},
	"usenet":{
		"enabled":false,"ready":false,"degraded":false,"connections":0,
		"catalog":{"usage_known":false,"used_bytes":null,"limit_bytes":0,
		"releases":0,"invalid":0,"locked":0,"unloaded":0,"remnants":0},
		"window_cache":{"enabled":false,"ready":false,"used_bytes":null,"limit_bytes":0,
		"hits":0,"misses":0,"writes":0,"refusals":0,"evictions":0,"corrupt":0},
		"window_warmup":{"enabled":false,"ready":false,"queued":0,"inflight":false,"paused":false,
		"enqueued":0,"dropped":0,"completed":0,"skipped":0,"failed":0,"pauses":0,"canceled":0,
		"fetch_starts":0,"estimated_bytes":0,"fetched_bytes":0}}`
	checkProjection(t, coreJSON, disabled, disabled)
}

func TestProjectionIsolatesBadStorage(t *testing.T) {
	const cache = `"cache":` + cacheDTO
	const news = `"usenet":` + usenetDTO
	for _, tc := range []struct{ field, old, bad string }{
		{cache, cacheDTO, "null"},
		{cache, `"enabled":true`, `"enabled":false`},
		{cache, `"degraded":false`, `"degraded":true`},
		{cache, `"enabled":true,"startup_verified"`, `"enabled":false,"startup_verified"`},
		{cache, `"heads":3`, `"heads":3,"heads":5`},
		{cache, `"paused":true`, `"paused":1`},
		{cache, `"tracked_bytes":0`, `"tracked_bytes":null`},
		{cache, `"used_bytes":null`, `"used_bytes":0`},
		{cache, `"startup_verified":true,`, ""},
		{cache, `"limit_bytes":1048576`, `"limit_bytes":-1`},
		{news, usenetDTO, "[]"},
		{news, `"enabled":true`, `"enabled":false`},
		{news, `"window_cache":{"enabled":true`, `"window_cache":{"enabled":false`},
		{news, `"window_warmup":{"enabled":true`, `"window_warmup":{"enabled":false`},
		{news, `"connections":8`, `"connections":8.2`},
		{news, `"fetched_bytes":9007199254740991`, `"fetched_bytes":9007199254740992`},
		{news, `"inflight":false`, `"inflight":null`},
		{news, `"invalid":1`, `"invalid":"private"`},
		{news, `"used_bytes":null`, `"used_bytes":0`},
		{news, `"used_bytes":0`, `"used_bytes":null`},
		{news, `"evictions":5,`, ""},
	} {
		keep := cache
		if tc.field == cache {
			keep = news
		}
		extra := strings.Replace(tc.field, tc.old, tc.bad, 1)
		checkProjection(t, coreJSON, extra+","+keep, keep)
	}
}

const daily = `"history":{"today":"2027-01-02","status":"ok","rows":[`
const dayRow = `{"day":"2027-01-02","app":"sonarr","protocol":"usenet","counts":{"rejected":1,"held":2}}`
const degraded = `"history":{"today":"2027-01-02","status":"degraded","rows":[]}`

func TestProjectionHistory(t *testing.T) {
	const full = daily + dayRow + `,{"day":"2026-12-04","app":"radarr","protocol":"torrent","counts":{
		"posts":3,"items":5,"deduplicated_posts":1,"deduplicated_items":2,"jobs":4,"retries":1,
		"saturated":1,"admission_failed":1,"staged":2,"interrupted":1,"failed":1,
		"client_imported_jobs":1,"client_failed_jobs":2,"client_mixed_jobs":3,"client_partial_jobs":4,
		"client_unknown_jobs":5,"client_unavailable_jobs":6,"client_overflow_jobs":1,
		"client_grabbed_rows":7,"client_imported_rows":8,"client_failed_rows":9007199254740991}}]}`
	for _, extra := range []string{"", daily + "]}", degraded, strings.Replace(degraded, "degraded", "busy", 1), full} {
		checkProjection(t, bridgeJSON, extra, extra)
	}
	extra := strings.NewReplacer(`"day":`, `"title":"private","day":`, `"today":`, `"detail":"private","today":`).Replace(full)
	checkProjection(t, bridgeJSON, extra, full)
}

func TestProjectionHistoryBounds(t *testing.T) {
	today := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	var rows []string
	for i := range 30 {
		for _, app := range []string{"sonarr", "radarr"} {
			for _, protocol := range []string{"torrent", "usenet"} {
				rows = append(rows, fmt.Sprintf(`{"day":%q,"app":%q,"protocol":%q,"counts":{"posts":1}}`,
					today.AddDate(0, 0, -i).Format(time.DateOnly), app, protocol))
			}
		}
	}
	full := daily + strings.Join(rows, ",") + "]}"
	checkProjection(t, bridgeJSON, full, full)
	checkProjection(t, bridgeJSON, daily+strings.Join(rows, ",")+","+dayRow+"]}", degraded)
}

func TestProjectionHistoryFailureKeepsJobs(t *testing.T) {
	const full = daily + dayRow + "]}"
	for _, bad := range []string{`"history":null`, `"history":[]`, strings.Replace(full, "2027-01-02", "2027-02-29", 1),
		strings.Replace(full, "2027-01-02", "private", 1)} {
		checkProjection(t, bridgeJSON, bad, "")
	}
	for _, bad := range []string{
		daily + dayRow + "," + dayRow + "]}",
		daily + strings.Replace(dayRow, "2027-01-02", "2027-01-01", 1) + "," + dayRow + "]}",
		strings.Replace(full, `"ok"`, `"busy"`, 1), strings.Replace(full, `"ok"`, `"private"`, 1),
		strings.Replace(full, "["+dayRow+"]", "null", 1),
	} {
		checkProjection(t, bridgeJSON, bad, degraded)
	}
	for _, tc := range []struct{ old, bad string }{
		{"2027-01-02", "2027-01-03"}, {"2027-01-02", "2026-12-03"}, {"2027-01-02", "2026-12-32"},
		{"sonarr", "private"}, {"usenet", "private"}, {"usenet", "torrent"}, {"held", "failed"},
		{"held", "history_polls"}, {"held", "private"}, {"held", "rejected"},
		{`"rejected":1,"held":2`, ""}, {`"held":2`, `"held":0`}, {`"held":2`, `"held":true`},
		{`"held":2`, `"held":-1`}, {`"held":2`, `"held":9007199254740992`},
	} {
		checkProjection(t, bridgeJSON, daily+strings.Replace(dayRow, tc.old, tc.bad, 1)+"]}", degraded)
	}
}
