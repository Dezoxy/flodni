package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const statusGroup = `{"app":"sonarr","protocol":"usenet","stage":"failed","reason":"none","outcome":"unknown","count":1}`
const statusFields = `"status":{"sampled_at":1800000000,"usenet":"enabled","history_checks":true,"groups":[`
const bridgeStatus = statusFields + statusGroup + `]}`

func TestBridgeStatusProjection(t *testing.T) {
	checkProjection(t, bridgeJSON, bridgeStatus, bridgeStatus)
	extra := strings.NewReplacer(`"sampled_at"`, `"url":"private","sampled_at"`, `"count"`, `"title":"private","count"`).Replace(bridgeStatus)
	checkProjection(t, bridgeJSON, extra, bridgeStatus)
	checkProjection(t, bridgeJSON, "", "")
	checkProjection(t, coreJSON, bridgeStatus, "")
	for _, second := range []string{"1", "253402300799"} {
		boundary := strings.Replace(bridgeStatus, "1800000000", second, 1)
		checkProjection(t, bridgeJSON, boundary, boundary)
	}

	for _, tc := range []struct{ old, invalid string }{
		{"1800000000", "0"}, {"1800000000", "253402300800"}, {"1800000000", "1.5"},
		{`"enabled"`, `"private"`}, {`"enabled"`, `"disabled"`}, {`"enabled"`, `"unavailable"`},
		{`"history_checks":true`, `"checks":true`}, {"true", "1"}, {"true", `false,"history_checks":true`},
		{"sonarr", "private"}, {`"protocol":"usenet"`, `"protocol":"private"`},
		{"failed", "private"}, {"failed", "on_hold"}, {"none", "rejected"}, {"unknown", "imported"},
		{`"count":1`, `"count":0`}, {`"count":1`, `"count":2`}, {`"count":1`, `"count":1.5`},
		{`"count":1`, `"count":1,"count":1`}, {statusGroup, ""}, {statusGroup, "null"},
		{"[" + statusGroup + "]", "null"},
	} {
		checkProjection(t, bridgeJSON, strings.Replace(bridgeStatus, tc.old, tc.invalid, 1), "")
	}
}

func TestBridgeStatusCompleteJournal(t *testing.T) {
	const held = `{"app":"radarr","protocol":"torrent","stage":"on_hold","reason":"readiness","outcome":"unknown","count":4}`
	const staged = `{"app":"sonarr","protocol":"usenet","stage":"staged","reason":"none","outcome":"imported","count":1}`
	const other = `{"app":"unknown","protocol":"usenet","stage":"on_hold","reason":"interrupted","outcome":"unknown","count":1}`
	rows := strings.Repeat(jobJSON+",", 199) + jobJSON
	base := fmt.Sprintf(`{"version":"2026.12.1","total_jobs":206,"truncated":true,"jobs":[%s]}`, rows)
	visible := strings.Replace(statusGroup, `"count":1`, `"count":200`, 1)
	full := statusFields + strings.Join([]string{visible, held, staged, other}, ",") + "]}"
	check := func(body, extra string, want bool) {
		t.Helper()
		got, ok := project([]byte(withFields(body, extra)), true, nil)
		out := object(got)
		if !ok || (out["status"] != nil) != want || out["jobs"] == nil {
			t.Error("unexpected status or missing jobs")
		}
	}
	check(base, full, true)
	for _, bad := range []string{
		strings.Replace(full, "readiness", "temporary", 1),
		strings.Replace(full, "interrupted", "readiness", 1),
		strings.Replace(full, "true", "false", 1),
		strings.Replace(full, `"app":"sonarr","protocol":"usenet","stage":"staged"`, `"app":"unknown","protocol":"usenet","stage":"staged"`, 1),
		strings.Replace(full, other, staged, 1),
		strings.Replace(full, "imported", "private", 1),
		strings.Replace(full, "200", "199", 1),
	} {
		check(base, bad, false)
	}
	for _, mode := range []string{"disabled", "unavailable"} {
		empty := strings.NewReplacer("enabled", mode, "true", "false").Replace(statusFields) + "]}"
		check(`{"version":"2026.12.1","total_jobs":0,"truncated":false,"jobs":[]}`, empty, true)
	}
}

func TestBridgeStatusGroupLimit(t *testing.T) {
	var groups []string
	for _, app := range []string{"sonarr", "radarr", "unknown"} {
		for _, protocol := range []string{"torrent", "usenet"} {
			add := func(stage, reason, outcome string) {
				groups = append(groups, fmt.Sprintf(`{"app":%q,"protocol":%q,"stage":%q,"reason":%q,"outcome":%q,"count":1}`,
					app, protocol, stage, reason, outcome))
			}
			for _, stage := range []string{"in_progress", "staged", "failed", "unknown"} {
				add(stage, "none", "unknown")
			}
			if app != "unknown" {
				for _, outcome := range []string{"imported", "failed", "mixed", "partial", "unavailable"} {
					add("staged", "none", outcome)
				}
			}
			if protocol == "torrent" {
				add("on_hold", "readiness", "unknown")
			} else {
				for _, reason := range []string{"temporary", "interrupted", "unknown"} {
					add("on_hold", reason, "unknown")
				}
			}
		}
	}
	projectGroups := func(rows []string) output {
		raw := "{" + statusFields + strings.Join(rows, ",") + "]}}"
		return statusProjection(object(object([]byte(raw))["status"]), int64(len(rows)))
	}
	if len(groups) != 56 || projectGroups(groups) == nil || projectGroups(append(groups, groups[0])) != nil {
		t.Error("unexpected status group limit")
	}
}

func TestBridgeJobFields(t *testing.T) {
	const job = `{"app":"sonarr","protocol":"torrent","title":"Example","stage":"staged","outcome":"unknown","reason":"none","detail":""}`
	projectJob := func(row string) ([]byte, bool) {
		return project([]byte(strings.Replace(bridgeJSON, jobJSON, row, 1)), true, []string{"Canary"})
	}
	for _, row := range []string{
		strings.Replace(job, `,"detail":""`, "", 1),
		strings.Replace(job, `"detail":""`, `"detail":null`, 1),
		strings.Replace(job, `"detail":""`, `"detail":false`, 1),
		strings.Replace(job, `"title"`, `"Title"`, 1),
		withFields(job, `"\u0074itle":"Example"`),
		withFields(job, `"age_seconds":1,"age_seconds":0`),
		withFields(job, `"extra":null,"extra":null`),
	} {
		if _, ok := projectJob(row); ok {
			t.Error("accepted missing, invalid or duplicate job field")
		}
	}
	row := strings.Replace(job, "Example", "Example Canary", 1)
	got, ok := projectJob(withFields(row, `"Title":"Canary","extra":{"path":"/canary"},"AGE_SECONDS":0`))
	const want = `[{"app":"sonarr","detail":"","outcome":"unknown","protocol":"torrent","reason":"none","stage":"staged","title":"Hidden title"}]`
	if !ok || string(object(got)["jobs"]) != want {
		t.Error("unexpected job fields or title screening")
	}
}

func TestBridgeReadinessHold(t *testing.T) {
	const job = `{"app":"radarr","protocol":"torrent","title":"Example","stage":"unknown","outcome":"unknown","reason":"unknown","detail":""}`
	for _, tc := range []struct{ row, marker, stage, reason string }{
		{job, "true", "on_hold", "readiness"},
		{job, "", "unknown", "unknown"},
		{job, "false", "unknown", "unknown"},
		{job, `"true"`, "unknown", "unknown"},
		{strings.Replace(job, "torrent", "usenet", 1), "true", "unknown", "unknown"},
		{strings.Replace(job, "unknown", "failed", 1), "true", "failed", "unknown"},
		{jobJSON, "true", "failed", "rejected"},
	} {
		row := tc.row
		if tc.marker != "" {
			row = withFields(row, `"readiness_hold":`+tc.marker)
		}
		got, ok := project([]byte(strings.Replace(bridgeJSON, jobJSON, row, 1)), true, nil)
		jobs, valid := read[[]map[string]string](object(got)["jobs"])
		if !ok || !valid || len(jobs) != 1 || jobs[0]["stage"] != tc.stage || jobs[0]["reason"] != tc.reason || len(jobs[0]) != 7 {
			t.Error("unexpected projected readiness hold")
		}
	}
}

func TestImportEvidenceProjection(t *testing.T) {
	const job = `{"app":"sonarr","protocol":"torrent","title":"Example","stage":"staged","outcome":"partial","reason":"none","detail":""}`
	const counts = `"import_evidence":{"targets":3,"imported":1,"failed":0,"ignored":1}`
	decodeJob := func(raw []byte) output {
		t.Helper()
		var value output
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	check := func(row, extra, want string) {
		t.Helper()
		fixture := strings.Replace(bridgeJSON, jobJSON, withFields(row, extra), 1)
		got, ok := project([]byte(fixture), true, nil)
		rows, valid := read[[]json.RawMessage](object(got)["jobs"])
		if !ok || !valid || len(rows) != 1 || !reflect.DeepEqual(decodeJob(rows[0]), decodeJob([]byte(withFields(row, want)))) {
			t.Errorf("wrong projection for %s", extra)
		}
	}
	for _, row := range []string{job, jobJSON} {
		check(row, "", "")
		check(row, `"age_seconds":0`, `"age_seconds":0`)
		check(row, `"age_seconds":70,"admitted_at":123`, `"age_seconds":70`)
		for _, bad := range []string{"-1", "null", "true", "1.5", "253402300800", `"private"`} {
			check(row, `"age_seconds":`+bad, "")
		}
	}
	check(jobJSON, `"age_seconds":0,`+counts, `"age_seconds":0`)
	check(job, counts, counts)
	unresolved := strings.Replace(job, "partial", "unknown", 1)
	waiting := strings.Replace(counts, `"imported":1`, `"imported":0`, 1)
	const admitted = `"timing_ms":{"admission":0}`
	const staged = `"timing_ms":{"admission":12,"staging":0}`
	const live = `"timing_ms":{"admission":12,"staging":0,"waiting":34}`
	const confirmed = `"timing_ms":{"admission":12,"staging":0,"confirmation":0}`
	check(jobJSON, admitted, admitted)
	check(jobJSON, staged, "")
	check(job, staged, staged)
	check(job, confirmed, "")
	check(unresolved, waiting+","+live, waiting+","+live)
	check(unresolved, live, "")
	check(unresolved, waiting+","+confirmed, waiting)
	for _, outcome := range []string{"imported", "failed"} {
		row := strings.Replace(job, "partial", outcome, 1)
		evidence := strings.Replace(waiting, `"`+outcome+`":0`, `"`+outcome+`":3`, 1)
		check(row, evidence+","+confirmed, evidence+","+confirmed)
		check(row, evidence+","+live, evidence)
		check(row, confirmed, "")
	}
	for _, bad := range []string{`null`, `false`, `1.5`, `-1`, `9007199254740992`, `"private"`, `{} `, `0,"private":0`, `0,"admission":0`} {
		check(job, strings.Replace(staged, ":12", ":"+bad, 1), "")
	}
	for _, reason := range []string{"import_blocked", "import_pending"} {
		field := `"queue_reason":"` + reason + `"`
		check(unresolved, waiting+","+field, waiting+","+field)
		check(unresolved, field, "")
		check(job, counts+","+field, counts)
		check(jobJSON, field, "")
	}
	for _, bad := range []string{`"private"`, `true`, `["import_blocked"]`, `null`, `{"path":"private"}`} {
		check(unresolved, waiting+`,"queue_reason":`+bad, waiting)
	}

	for _, bad := range []string{
		strings.Replace(counts, "{", `{"private":1,`, 1),
		strings.Replace(counts, "{", `{"ignored":2,`, 1),
		strings.Replace(counts, ":3,", ":1,", 1),
		strings.Replace(counts, ":3,", ":249,", 1),
		strings.Replace(counts, ":3,", ":-1,", 1),
		strings.Replace(counts, ":1,", ":true,", 1),
		strings.Replace(counts, ":0,", ":1,", 1),
		strings.Replace(counts, ":0,", ":0.5,", 1),
		strings.Replace(counts, ":1}", ":-1}", 1),
	} {
		check(job, `"age_seconds":1,`+bad, `"age_seconds":1`)
	}
	for _, outcome := range []string{"unknown", "unavailable", "imported", "failed", "mixed"} {
		check(strings.Replace(job, "partial", outcome, 1), counts, "")
	}
	check(strings.Replace(job, "sonarr", "radarr", 1), counts, "")
}
