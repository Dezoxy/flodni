package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPlayerLabelProjection(t *testing.T) {
	const session = `{"title":"Test","source":"torrent","size_bytes":10,"bytes_served":0,"reads":0,
		"failed_reads":0,"stalls":0,"stalls_after_seek":0,"max_stall_ms":0,"confirmed":true,
		"session_age_seconds":1,"first_byte_ms":null,"ahead_bytes":null,"player_offset":0,
		"frontier_offset":0,"last_read_offset":0,"peers":null,"seeders":null,"rate_bps":null}`
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	check := func(row, extra, want string) {
		t.Helper()
		payload := withFields(base, `"sessions_visible":true,"sessions":[`+withFields(row, extra)+`]`)
		body, ok := project([]byte(payload), false, []string{"canary"})
		var got struct{ Sessions []fields }
		if !ok || json.Unmarshal(body, &got) != nil || len(got.Sessions) != 1 || string(got.Sessions[0]["title"]) != `"Test"` {
			t.Fatal("optional label broke the session")
		}
		raw, present := got.Sessions[0]["player_label"]
		label, valid := read[string](raw)
		if present != (want != "") || present && (!valid || label != want) {
			t.Error("unexpected player label projection")
		}
	}
	for _, label := range []string{"Living room TV", "L’été (2)", strings.Repeat("é", 32)} {
		check(session, `"player_label":"`+label+`"`, label)
	}
	for _, value := range []string{`null`, `42`, `true`, `{}`, `["TV"]`, `""`, `" "`, `"TV\n"`,
		`"https://example.invalid"`, `"host.local"`, `"/private/path"`, `"192 0 2 1"`, `"127.0.0.1"`,
		`"2001:db8::1"`, `"prefixdeadbeefsuffix"`, `"Bearer value"`, `"API-key"`, `"paſſword"`, `"tt1234567"`,
		`"TV canary"`, `"123456789"`, `"abcdefghijklmnopqrstuvwxyz"`, `"TV [1]"`, `"TV\u202e"`,
		`"` + strings.Repeat("é", 32) + `a"`} {
		check(session, `"player_label":`+value, "")
	}
	check(session, "", "")
	for _, row := range []string{strings.Replace(session, "true", "false", 1),
		strings.Replace(session, "torrent", "usenet", 1), strings.Replace(session, "torrent", "unknown", 1)} {
		check(row, `"player_label":"TV"`, "")
	}
}
