package main

import (
	"strings"
	"testing"
)

func TestPlaybackWindowProjection(t *testing.T) {
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	session := withFields(strings.Replace(activitySession, `"failed_reads":0`, `"failed_reads":1`, 1), strings.Replace(plexDTO, "playing", "unknown", 1))
	rows := func(s string) string { return `"sessions_visible":true,"sessions":[` + s + `]` }
	const window = `"playback_window":{"schema":1,"plex_age_ms":9999,"sessions":[[60000,0,45,1]]}`
	const extra = `"timeline":{"pending_ms":60000,"seek_age_ms":0,"failure_age_ms":45,"plex_age_ms":9999,"buffering":true,"ambiguous":false}`
	checkProjection(t, base, rows(session)+","+window, rows(withFields(session, extra)))
	checked := strings.Replace(session, `"failed_reads":1`, `"failed_reads":0`, 1)
	checkProjection(t, base, rows(checked)+","+window, rows(withFields(checked, extra)))
	usenet := strings.Replace(checked, "torrent", "usenet", 1)
	checkProjection(t, base, rows(usenet)+","+window, rows(usenet))
	for _, bad := range []string{
		strings.Replace(window, "60000", "60001", 1), strings.Replace(window, "9999", "10000", 1),
		strings.Replace(window, "0,45", "-1,45", 1), strings.Replace(window, "45,1", "45,2", 1),
		strings.Replace(window, "45,1", "45,3", 1), strings.Replace(window, "45,1", "45,1,1", 1),
		strings.Replace(window, "45,1", `45,"private"`, 1), strings.Replace(window, "schema\":1", "schema\":2", 1),
		strings.Replace(window, "[[", "[null,[", 1), strings.Replace(window, `"sessions"`, `"extra":1,"sessions"`, 1),
	} {
		checkProjection(t, base, rows(session)+","+bad, rows(session))
	}
	checkProjection(t, base, rows(activitySession)+","+window, rows(activitySession))
	checkProjection(t, base, rows(activitySession)+","+strings.NewReplacer("9999", "null", "60000,0,45,1", "0,null,null,0").Replace(window),
		rows(withFields(activitySession, `"timeline":{"pending_ms":0,"seek_age_ms":null,"failure_age_ms":null,"plex_age_ms":null,"buffering":false,"ambiguous":false}`)))
}

func TestFilePlaybackWindowProjection(t *testing.T) {
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":2`, 1)
	file := withFields(activitySession, withFields(filePlaybackDTO, `"viewer_label":"Guest","player_label":"Tablet"`))
	reader := withFields(activitySession, plexDTO)
	rows := func(first, second string) string {
		return `"sessions_visible":true,"sessions":[` + first + "," + second + "]"
	}
	const duplicate = `[null,null,null,2]`
	const window = `"playback_window":{"schema":1,"plex_age_ms":100,"sessions":[` + duplicate + `,[0,12,null,0]]}`
	const ambiguous = `"timeline":{"pending_ms":null,"seek_age_ms":null,"failure_age_ms":null,"plex_age_ms":null,"buffering":false,"ambiguous":true}`
	timed := withFields(reader, `"timeline":{"pending_ms":0,"seek_age_ms":12,"failure_age_ms":null,"plex_age_ms":100,"buffering":false,"ambiguous":false}`)
	input := rows(file, reader)
	checkProjection(t, base, input+","+window, rows(withFields(file, ambiguous), timed))
	// Older Core responses can carry a webhook device even without a
	// unique Plex match. Only a single open may use that fallback.
	legacy := withFields(activitySession, `"player_label":"Old device"`)
	const individual = `"timeline":{"pending_ms":0,"seek_age_ms":12,"failure_age_ms":null,"plex_age_ms":null,"buffering":false,"ambiguous":false}`
	noAge := strings.Replace(window, "100", "null", 1)
	checkProjection(t, base, rows(legacy, legacy)+","+noAge, rows(withFields(activitySession, ambiguous), withFields(legacy, individual)))
	checkProjection(t, base, rows(file, activitySession)+","+noAge, rows(withFields(file, ambiguous), withFields(activitySession, individual)))
	for _, invalid := range []string{"null", "[null,null,null,0]", "[null,null,null,4]", "[0,null,null,2]", "[null,null,null,1]"} {
		checkProjection(t, base, input+","+strings.Replace(window, duplicate, invalid, 1), rows(activitySession, timed))
	}
	for _, bad := range []string{
		`"playback_window":null`, strings.Replace(window, "100", "10000", 1),
		strings.Replace(window, duplicate+",", "", 1), window + `,"Playback_window":{}`,
		window + "," + strings.Replace(window, "playback_window", "PLAYBACK_WINDOW", 1),
		strings.Replace(window, "playback_window", "Playback_window", 1), window + `,"Sessions":[]`,
	} {
		checkProjection(t, base, input+","+bad, rows(activitySession, reader))
	}
}

func TestPlaybackFailureTimingProjection(t *testing.T) {
	const last = `["2028-02-29T04:30Z","v2028.2.0","interrupted",1,1,2400]`
	base := visibleHistory + "," + playHistory(dailyPlay, recentPlay+","+recentPlay+","+last+","+missedStart)
	const timing = `"playback_failure_timing":{"schema":1,"incidents":[[0,0,"early",0],null,[15000,15000,"playback",null],[22000,22000,"after_seek",null]]}`
	checkProjection(t, coreJSON, base+","+timing, base+","+timing)
	for _, bad := range []string{
		strings.Replace(timing, "schema\":1", "schema\":2", 1), strings.Replace(timing, "null,[", "[", 1),
		strings.Replace(timing, "early", "private", 1), strings.Replace(timing, "0,0", "0,1", 1),
		strings.Replace(timing, "early", "unknown", 1), strings.Replace(timing, "15000,15000", "14999,14999", 1),
		strings.Replace(timing, `"after_seek",null`, `"after_seek",0`, 1), strings.Replace(timing, "0,0", "0,0,0", 1),
		strings.Replace(timing, `"early",0`, `"early",-1`, 1), strings.Replace(timing, "0,0", "-1,-1", 1),
	} {
		checkProjection(t, coreJSON, base+","+bad, base)
	}
	checkProjection(t, coreJSON, visibleHistory+","+timing, visibleHistory)
}
