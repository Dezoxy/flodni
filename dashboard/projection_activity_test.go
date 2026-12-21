package main

import (
	"bytes"
	"strings"
	"testing"
)

const activitySession = `{"title":"Test","source":"torrent","size_bytes":1000,"bytes_served":100,"reads":10,
	"failed_reads":0,"stalls":8,"stalls_after_seek":3,"max_stall_ms":1500,"confirmed":true,
	"session_age_seconds":40,"first_byte_ms":null,"ahead_bytes":39,"player_offset":0,
	"frontier_offset":0,"last_read_offset":0,"peers":null,"seeders":null,"rate_bps":null}`
const activityDTO = `"activity":{"age_ms":6000,"interval_ms":1,"delivery_bps":12,"average_bps":10,
	"buffer_seconds":3,"ram_bytes":0,"disk_bytes":80,"fetch_bytes":20}`
const stallDTO = `{"age_ms":0,"duration_ms":1500,"after_seek":true}`
const stallsDTO = `"recent_stalls":[` + stallDTO + `,{"age_ms":1500,"duration_ms":1000,"after_seek":false}]`
const plexDTO = `"plex":{"position_ms":0,"duration_ms":3600000,"state":"playing","decision":"directplay",
	"client":"Plex for Android (TV)","video_codec":"hevc","audio_codec":"eac3","resolution":"4k"}`

func checkSessionProjection(t *testing.T, session, extra, want string) {
	t.Helper()
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	rows := func(fields string) string {
		return `"sessions_visible":true,"sessions":[` + withFields(session, fields) + "]"
	}
	checkProjection(t, base, rows(extra), rows(want))
}

func TestSessionProjectionPumpOffset(t *testing.T) {
	for _, extra := range []string{"", `"pump_offset":0`, `"pump_offset":750`, `"pump_offset":1000`} {
		checkSessionProjection(t, activitySession, extra, extra)
	}
	for _, invalid := range []string{"null", "-1", "1001", "0.5", "true", `"private"`, "9007199254740992"} {
		checkSessionProjection(t, activitySession, `"pump_offset":`+invalid, "")
	}
	for _, source := range []string{"usenet", "unknown"} {
		row := strings.Replace(activitySession, "torrent", source, 1)
		checkSessionProjection(t, row, `"pump_offset":750`, "")
	}
}

func TestSessionProjectionOptionalGroups(t *testing.T) {
	const all = activityDTO + "," + stallsDTO + "," + plexDTO
	for _, extra := range []string{"", activityDTO, stallsDTO, plexDTO, all, `"recent_stalls":[]`} {
		checkSessionProjection(t, activitySession, extra, extra)
	}
	checkSessionProjection(t, activitySession, strings.ReplaceAll(all, "{", `{"path":"private","address":"private",`), all)
	checkSessionProjection(t, activitySession, `"activity":null,"recent_stalls":null,"plex":null`, "")

	const idle = `"activity":{"age_ms":0,"interval_ms":6000,"delivery_bps":0,"average_bps":0,
		"buffer_seconds":null,"ram_bytes":null,"disk_bytes":null,"fetch_bytes":null}`
	usenet := strings.Replace(activitySession, "torrent", "usenet", 1)
	checkSessionProjection(t, activitySession, idle, idle)
	checkSessionProjection(t, usenet, idle+","+plexDTO, idle+","+plexDTO)
	checkSessionProjection(t, usenet, all, stallsDTO+","+plexDTO)
	short := strings.NewReplacer(`"average_bps":10`, `"average_bps":40`, `"buffer_seconds":3`, `"buffer_seconds":0`).Replace(activityDTO)
	checkSessionProjection(t, activitySession, short, short)
}

func TestSessionProjectionInvalidActivity(t *testing.T) {
	for _, tc := range []struct{ old, bad string }{
		{`"age_ms":6000`, `"age_ms":6001`},
		{`"interval_ms":1`, `"interval_ms":0`},
		{`"interval_ms":1`, `"interval_ms":6001`},
		{`"delivery_bps":12`, `"delivery_bps":0`},
		{`"average_bps":10`, `"average_bps":0`},
		{`"buffer_seconds":3`, `"buffer_seconds":4`},
		{`"ram_bytes":0`, `"ram_bytes":-1`},
		{`"disk_bytes":80`, `"disk_bytes":9007199254740992`},
		{`"fetch_bytes":20`, `"fetch_bytes":"20"`},
		{`"ram_bytes":0,`, ""},
		{`"ram_bytes":0`, `"ram_bytes":null`},
		{`"disk_bytes":80`, `"disk_bytes":null`},
		{`"fetch_bytes":20`, `"fetch_bytes":null`},
		{`"delivery_bps":12`, `"delivery_bps":12,"delivery_bps":12`},
	} {
		bad := strings.Replace(activityDTO, tc.old, tc.bad, 1)
		checkSessionProjection(t, activitySession, bad+","+stallsDTO, stallsDTO)
	}
	unknownAhead := strings.Replace(activitySession, `"ahead_bytes":39`, `"ahead_bytes":null`, 1)
	checkSessionProjection(t, unknownAhead, activityDTO, "")
}

func TestSessionProjectionStalls(t *testing.T) {
	eight := `"recent_stalls":[` + strings.Repeat(stallDTO+",", 7) + stallDTO + "]"
	checkSessionProjection(t, activitySession, eight, eight)
	for _, bad := range []string{
		strings.Replace(eight, "[", "["+stallDTO+",", 1),
		strings.Replace(stallsDTO, stallDTO, "null", 1),
		strings.Replace(stallsDTO, `"age_ms":0`, `"age_ms":1501`, 1),
		strings.Replace(stallsDTO, `"duration_ms":1000`, `"duration_ms":999`, 1),
		strings.Replace(stallsDTO, `"duration_ms":1000`, `"duration_ms":-1`, 1),
		strings.Replace(stallsDTO, `"after_seek":false`, `"after_seek":0`, 1),
		strings.Replace(stallsDTO, `"age_ms":0,`, "", 1),
	} {
		checkSessionProjection(t, activitySession, bad+","+activityDTO, activityDTO)
	}
}

func TestSessionProjectionPlex(t *testing.T) {
	const unknown = `"plex":{"position_ms":null,"duration_ms":null,"state":"unknown","decision":"unknown",
		"client":"unknown","video_codec":"unknown","audio_codec":"unknown","resolution":"unknown"}`
	checkSessionProjection(t, activitySession, unknown, unknown)
	labeled := withFields(plexDTO, `"player_label":"Living room TV"`)
	checkSessionProjection(t, activitySession, labeled, labeled)
	for _, session := range []string{
		strings.Replace(activitySession, "torrent", "unknown", 1),
		strings.Replace(activitySession, `"confirmed":true`, `"confirmed":false`, 1),
	} {
		checkSessionProjection(t, session, labeled+","+stallsDTO, stallsDTO)
	}
	for _, label := range []string{"TV [1]", "deadbeef", "192 0 2 1", "host.local", strings.Repeat("é", 33)} {
		checkSessionProjection(t, activitySession, strings.Replace(labeled, "Living room TV", label, 1), plexDTO)
	}
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	body := withFields(base, `"sessions_visible":true,"sessions":[`+withFields(activitySession, labeled)+"]")
	got, ok := project([]byte(body), false, []string{"Living room"})
	if !ok || bytes.Contains(got, []byte("Living room")) || !bytes.Contains(got, []byte(`"plex":`)) {
		t.Fatal("configured secret must remove only the label")
	}
	for _, old := range []string{`"playing"`, `"directplay"`, `"Plex for Android (TV)"`, `"hevc"`, `"eac3"`, `"4k"`} {
		bad := strings.Replace(plexDTO, old, `"private"`, 1)
		checkSessionProjection(t, activitySession, bad+","+stallsDTO, stallsDTO)
	}
	for _, bad := range []string{
		strings.Replace(plexDTO, `"position_ms":0`, `"position_ms":3600001`, 1),
		strings.Replace(plexDTO, `"position_ms":0`, `"position_ms":-1`, 1),
		strings.Replace(plexDTO, `"duration_ms":3600000`, `"duration_ms":0`, 1),
		strings.Replace(plexDTO, `"duration_ms":3600000,`, "", 1),
	} {
		checkSessionProjection(t, activitySession, bad+","+activityDTO, activityDTO)
	}
}
