package main

import (
	"strings"
	"testing"
)

func TestProjectionUsenetBody(t *testing.T) {
	const local = `"usenet":` + usenetDTO
	const visible = local + `,"sessions_visible":true,"sessions":[]`
	const idle = `"usenet_body":{"samples":0,"verified":0,"missing":0,"timeout":0,"canceled":0,"invalid":0,"unconfirmed":0,"latest":"none","age_seconds":null,"verified_age_seconds":null}`
	const full = `"usenet_body":{"samples":64,"verified":0,"missing":60,"timeout":1,"canceled":1,"invalid":1,"unconfirmed":1,"latest":"missing","age_seconds":0,"verified_age_seconds":100}`
	const first = `"usenet_body":{"samples":1,"verified":1,"missing":0,"timeout":0,"canceled":0,"invalid":0,"unconfirmed":0,"latest":"verified","age_seconds":0,"verified_age_seconds":0}`
	for _, valid := range []string{idle, full, first, strings.Replace(full, "100", "null", 1)} {
		checkProjection(t, coreJSON, visible+","+valid, visible+","+valid)
	}
	// Use independent ages so the ordering check cannot mask an uptime violation.
	noSuccess := strings.Replace(full, "100", "null", 1)
	for _, window := range []string{full, strings.Replace(noSuccess, `"age_seconds":0`, `"age_seconds":100`, 1)} {
		for _, up := range []string{"100", "101"} {
			base := strings.Replace(coreJSON, `"uptime_seconds":123`, `"uptime_seconds":`+up, 1)
			checkProjection(t, base, visible+","+window, visible+","+window)
		}
		base := strings.Replace(coreJSON, `"uptime_seconds":123`, `"uptime_seconds":99`, 1)
		checkProjection(t, base, visible+","+window, visible)
	}
	out := output{"usenet": output{"enabled": true, "ready": true}}
	projectUsenetBody(object([]byte("{"+full+"}")), out)
	if _, ok := out["usenet_body"]; ok {
		t.Fatal("age accepted without validated uptime")
	}
	for _, base := range []string{local, strings.Replace(visible, "visible\":true", "visible\":false", 1),
		strings.Replace(visible, `"ready":true`, `"ready":false`, 1), `"sessions_visible":true,"sessions":[]`} {
		checkProjection(t, coreJSON, base+","+full, base)
	}
	for _, malformed := range []string{
		strings.Replace(full, "60", "61", 1),
		strings.Replace(full, "64", "65", 1),
		strings.Replace(full, "64", "-1", 1),
		strings.Replace(full, `"missing"`, `"missing":0,"missing"`, 1),
		strings.Replace(full, `"latest":"missing"`, `"latest":"verified"`, 1),
		strings.Replace(full, `"latest":"missing"`, `"latest":"private"`, 1),
		strings.Replace(full, `"samples"`, `"address":"private","samples"`, 1),
		strings.Replace(full, "100", "9007199254740992", 1),
		strings.Replace(full, "100", "false", 1),
		strings.Replace(full, "100", "-1", 1),
		strings.Replace(full, "100", "0.5", 1),
		strings.Replace(full, "seconds\":0", "seconds\":101", 1),
		strings.Replace(first, "verified_age_seconds\":0", "verified_age_seconds\":null", 1),
		strings.Replace(first, "verified_age_seconds\":0", "verified_age_seconds\":1", 1),
		strings.Replace(idle, "null", "0", 1),
		strings.Replace(idle, "verified_age_seconds\":null", "verified_age_seconds\":0", 1),
	} {
		checkProjection(t, coreJSON, visible+","+malformed, visible)
	}
}
