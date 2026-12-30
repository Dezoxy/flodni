package main

import (
	"strings"
	"testing"
)

func TestProjectionCatalogRetirement(t *testing.T) {
	const base = `"usenet":` + usenetDTO
	const ok = `"retirement":{"age_seconds":180,"mode":"apply","status":"ok","stats":{
 "grace_days":14,"quota_bytes":1048576,
 "active":{"count":10,"bytes":786432},"referenced":{"count":6,"bytes":524288},
 "unlinked":{"count":4,"bytes":262144},"eligible":{"count":2,"bytes":131072},
 "quarantined":{"count":3,"bytes":70000},"moved":{"count":1,"bytes":5000},
 "restored":{"count":0,"bytes":0},"growth_bytes_per_day":130000,"days_to_quota":3}}`
	check := func(raw, want string) {
		t.Helper()
		checkProjection(t, coreJSON, withFields(base, raw), withFields(base, want))
	}
	check("", "")
	check(ok, ok)
	rebind := strings.NewReplacer(`"mode":"apply"`, `"mode":"rebind"`, `"count":2,"bytes":131072`, `"count":0,"bytes":0`, `"count":1,"bytes":5000`, `"count":0,"bytes":0`, `"growth_bytes_per_day":130000,"days_to_quota":3`, `"growth_bytes_per_day":null,"days_to_quota":null`).Replace(ok)
	check(rebind, rebind)
	held := strings.NewReplacer(`"count":6,"bytes":524288`, `"count":0,"bytes":0`, `"count":4,"bytes":262144`, `"count":10,"bytes":786432`).Replace(rebind)
	check(held, held)
	check(strings.Replace(held, `"count":3,"bytes":70000`, `"count":0,"bytes":0`, 1), "")
	check(strings.Replace(held, `"mode":"rebind"`, `"mode":"apply"`, 1), "")
	check(strings.Replace(rebind, `"growth_bytes_per_day":null`, `"growth_bytes_per_day":0`, 1), "")
	check(strings.Replace(rebind, `"count":0,"bytes":0`, `"count":1,"bytes":100`, 1), "")
	upper := strings.Replace(ok, `"grace_days":14`, `"grace_days":36500`, 1)
	check(upper, upper)
	for _, change := range [][2]string{
		{`"age_seconds":180`, `"age_seconds":-1`},
		{`"mode":"apply"`, `"mode":"private"`},
		{`"status":"ok"`, `"status":"deferred"`},
		{`"grace_days":14`, `"grace_days":0`},
		{`"grace_days":14`, `"grace_days":1`},
		{`"grace_days":14`, `"grace_days":13`},
		{`"grace_days":14`, `"grace_days":36501`},
		{`"quota_bytes":1048576`, `"quota_bytes":2147483649`},
		{`"count":10`, `"count":9`},
		{`"bytes":786432`, `"bytes":786433`},
		{`"count":2`, `"count":5`},
		{`"count":1,`, `"count":4,`},
		{`"count":0`, `"count":1`},
		{`"bytes":131072`, `"bytes":262145`},
		{`"bytes":5000`, `"bytes":9007199254740992`},
		{`"days_to_quota":3`, `"days_to_quota":2`},
		{`"growth_bytes_per_day":130000`, `"growth_bytes_per_day":null`},
		{`"days_to_quota":3`, `"days_to_quota":true`},
		{`"bytes":70000`, `"bytes":70000,"name":"private"`},
		{`"age_seconds":180`, `"age_seconds":180,"age_seconds":2`},
	} {
		bad := strings.Replace(ok, change[0], change[1], 1)
		if bad == ok {
			t.Fatal("fixture replacement missed")
		}
		check(bad, "")
	}
	for _, rate := range []string{"-3", "0", "null"} {
		sparse := strings.NewReplacer(`"days_to_quota":3`, `"days_to_quota":null`, `"growth_bytes_per_day":130000`, `"growth_bytes_per_day":`+rate).Replace(ok)
		check(sparse, sparse)
	}
	for _, status := range []string{"deferred", "failed"} {
		report := `"retirement":{"age_seconds":180000,"mode":"restore","status":"` + status + `"}`
		check(report, report)
		check(withFields(report, `"private":"canary"`), "")
	}
}
