package main

import (
	"strings"
	"testing"
)

const beforeStage = `"removals":{"torrent_before_staging":1,"usenet_before_staging":0}`
const mountedActivity = `"mounted_activity":{"pending":8,"delayed":4,"limit":8,"delay_seconds":60,"refused":1,"followup_skipped":1,
	"first_attempts":10,"first_sampled":1,"first_busy":3,"first_timeout":2,"first_unavailable":2,"first_mismatch":1,
	"followup_attempts":2,"followup_sampled":1,"followup_busy":0,"followup_timeout":0,"followup_unavailable":0,"followup_mismatch":0}`
const usenetActivity = `"usenet_activity":{"slots_active":1,"slots_peak":2,"slots_limit":2,"wait_ms":1,"wait_count":9,
	"probe_ms":31,"probe_count":9,"retries":1,"refusals":4,"admission_unavailable":1,"invalid_upload":1,"upload_busy":1,"slots_busy":1,
	"admission_rejected":1,"article_missing":1,"core_busy":1,"core_timeout":1,"core_failure":1,"core_malformed":1,"core_storage":1,
	"provider_timeout":1,"provider_other":1,"staging_failure":1,"bridge_storage":2,"journal_failure":1,"worker_failure":2,"transport_failure":2}`

func TestBridgeActivityProjection(t *testing.T) {
	const all = beforeStage + "," + mountedActivity + "," + usenetActivity
	checkProjection(t, bridgeJSON, all, all)
	checkProjection(t, coreJSON, all, "")
	for _, single := range []string{`"removals":{"torrent_before_staging":9007199254740991}`, `"removals":{"usenet_before_staging":0}`} {
		checkProjection(t, bridgeJSON, single, single)
	}
	for _, group := range []string{beforeStage, mountedActivity, usenetActivity} {
		for _, invalid := range []string{"null", "true", "1.5", "-1", "9007199254740992", `"private"`} {
			checkProjection(t, bridgeJSON, strings.Replace(group, ":1,", ":"+invalid+",", 1), "")
		}
		checkProjection(t, bridgeJSON, strings.Replace(group, "{", `{"private":42,`, 1), "")
	}
	for _, tc := range []struct{ field, bad string }{
		{`"torrent_before_staging":1`, `"torrent_before_staging":1,"torrent_before_staging":0`},
		{`"pending":8`, `"pending":9`}, {`"pending":8`, `"pending":3`}, {`"delayed":4`, `"delayed":5`},
		{`"delay_seconds":60`, `"delay_seconds":30`}, {`"limit":8`, `"limit":9`},
		{`"first_attempts":10`, `"first_attempts":8`}, {`"followup_sampled":1`, `"followup_sampled":3`},
		{`"followup_attempts":2`, `"followup_attempts":3`}, {`"first_busy":3,`, ""},
		{`"slots_active":1`, `"slots_active":3`}, {`"slots_peak":2`, `"slots_peak":3`},
		{`"slots_limit":2`, `"slots_limit":4`}, {`"wait_count":9`, `"wait_count":0`}, {`"wait_count":9`, `"wait_count":8`},
		{`"refusals":4`, `"refusals":3`}, {`"article_missing":1`, `"article_missing":2`},
		{`"bridge_storage":2`, `"bridge_storage":3`}, {`"provider_other":1,`, ""},
	} {
		want := beforeStage + "," + mountedActivity
		if strings.Contains(mountedActivity, tc.field) {
			want = beforeStage + "," + usenetActivity
		} else if strings.Contains(beforeStage, tc.field) {
			want = mountedActivity + "," + usenetActivity
		}
		checkProjection(t, bridgeJSON, strings.Replace(all, tc.field, tc.bad, 1), want)
	}
	if _, ok := project([]byte(withFields(strings.Replace(bridgeJSON, "2026.12.1", "unsupported", 1), all)), true, nil); ok {
		t.Error("optional groups bypassed version check")
	}
}

const mountedDetailsFixture = `"mounted_details":{"first_playback_guard":1,"first_missing_header":1,"first_helper_failure":0,"first_discarded":12,
        "followup_playback_guard":0,"followup_missing_header":0,"followup_helper_failure":0,"followup_discarded":1}`

func TestMountedDetailsRequireValidPassesAndPreserveOlderSnapshots(t *testing.T) {
	const details = mountedDetailsFixture
	checkProjection(t, bridgeJSON, mountedActivity, mountedActivity)
	checkProjection(t, bridgeJSON, details, "")
	checkProjection(t, bridgeJSON, mountedActivity+","+details, mountedActivity+","+details)
	for _, bad := range []string{
		strings.Replace(details, "first_playback_guard", "private", 1),
		strings.Replace(details, "{", `{"first_discarded":1,`, 1),
		strings.Replace(details, ":12,", ":9007199254740992,", 1),
		strings.Replace(details, ":12,", ":-1,", 1),
		strings.Replace(details, ":12,", ":1.5,", 1),
		strings.Replace(details, ":12,", `:"private",`, 1),
		strings.Replace(details, `"first_missing_header":1`, `"first_missing_header":2`, 1),
		strings.Replace(details, `"followup_helper_failure":0`, `"followup_helper_failure":1`, 1),
		strings.Replace(details, `"followup_discarded":1`, `"followup_discarded":2`, 1),
	} {
		checkProjection(t, bridgeJSON, mountedActivity+","+bad, mountedActivity)
	}
}

func TestBridgeAdmissionWindow(t *testing.T) {
	const counts = `{"new_jobs":10,"deduplicated_posts":0,"refused_retries":1,"retries":1,"refusals":4,
		"admission_unavailable":1,"invalid_upload":1,"upload_busy":1,"slots_busy":1,"admission_rejected":1,
		"article_missing":1,"core_busy":1,"core_timeout":1,"core_failure":1,"core_malformed":1,"core_storage":1,
		"provider_timeout":1,"provider_other":1,"staging_failure":1,"bridge_storage":2,"journal_failure":1,
		"worker_failure":2,"transport_failure":2}`
	const window = `"usenet_admission":{"today":"2028-02-29","days":30,"window":256,"samples":256,
		"wait_p95_ms":0,"wait_p99_ms":1,"probe_p95_ms":3,"probe_p99_ms":9007199254740991,`
	const healthy = window + `"status":"ok","counts":` + counts + `}`
	const degraded = window + `"status":"degraded","counts":{}}`
	const empty = `"usenet_admission":{"today":"2027-01-01","days":30,"window":256,"samples":0,
		"wait_p95_ms":null,"wait_p99_ms":null,"probe_p95_ms":null,"probe_p99_ms":null,"status":"ok","counts":` + counts + `}`
	const both = beforeStage + "," + mountedActivity + "," + mountedDetailsFixture + "," + usenetActivity + "," + healthy
	checkProjection(t, bridgeJSON, both, both)
	checkProjection(t, bridgeJSON, strings.Replace(both, mountedActivity+",", "", 1), beforeStage+","+usenetActivity+","+healthy)
	saturated := strings.NewReplacer(`"refusals":4`, `"refusals":9007199254740991`,
		`"slots_busy":1`, `"slots_busy":9007199254740991`).Replace(healthy)
	for _, valid := range []string{healthy, degraded, empty, saturated} {
		checkProjection(t, bridgeJSON, valid, valid)
		checkProjection(t, coreJSON, valid, "")
	}
	for _, tc := range []struct{ field, bad string }{
		{"2028-02-29", "2027-02-29"}, {"2028-02-29", "0000-01-01"}, {`"days":30`, `"days":29`},
		{`"window":256`, `"window":255`}, {`"samples":256`, `"samples":257`}, {`"samples":256`, `"samples":19`},
		{`"samples":256`, `"samples":0`}, {`"samples":256`, `"private":1,"samples":256`},
		{`"wait_p95_ms":0`, `"wait_p95_ms":2`}, {`"probe_p95_ms":3`, `"probe_p95_ms":null`},
		{`"wait_p99_ms":1`, `"wait_p99_ms":-1`}, {"9007199254740991", "9007199254740992"},
		{`"ok"`, `"degraded"`}, {`"ok"`, `"busy"`}, {counts, "{}"}, {counts, "[]"},
		{`"new_jobs":10`, `"private":1,"new_jobs":10`}, {`"new_jobs":10`, `"new_jobs":10,"new_jobs":1`},
		{`"refusals":4`, `"refusals":3`}, {`"refused_retries":1`, `"refused_retries":2`},
		{`"bridge_storage":2`, `"bridge_storage":3`}, {`"provider_other":1,`, ""},
		{`"new_jobs":10`, `"new_jobs":9007199254740992`}, {`"retries":1`, `"retries":1.5`},
	} {
		bad := strings.Replace(healthy, tc.field, tc.bad, 1)
		checkProjection(t, bridgeJSON, usenetActivity+","+bad, usenetActivity)
	}
	checkProjection(t, bridgeJSON, strings.Replace(empty, "null", "0", 1), "")
	checkProjection(t, bridgeJSON, strings.Replace(degraded, "{}", "null", 1), "")
}
