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

func TestSessionProjectionCachedAhead(t *testing.T) {
	row := strings.NewReplacer(`"ahead_bytes":39`, `"ahead_bytes":null`,
		`"frontier_offset":0`, `"frontier_offset":null`).Replace(activitySession)
	const end = `"last_read_end":100`
	const cached = `"cached_ahead_bytes":1`
	for _, value := range []string{"1", "900"} {
		full := end + `,"cached_ahead_bytes":` + value
		checkSessionProjection(t, row, full, full)
	}
	for _, invalid := range []string{"null", "-1", "0", "901", "0.5", "true", `"private"`, "9007199254740992"} {
		checkSessionProjection(t, row, end+`,"cached_ahead_bytes":`+invalid, end)
	}
	large := strings.Replace(row, `"size_bytes":1000`, `"size_bytes":2147483648`, 1)
	const limit = end + `,"cached_ahead_bytes":1073741824`
	checkSessionProjection(t, large, limit, limit)
	checkSessionProjection(t, large, end+`,"cached_ahead_bytes":1073741825`, end)
	for _, tc := range []struct{ old, replace, want string }{
		{"torrent", "usenet", ""}, {"torrent", "unknown", ""},
		{`"last_read_offset":0`, `"last_read_offset":null`, ""},
		{`"last_read_offset":0`, `"last_read_offset":101`, ""},
		{`"last_read_offset":0`, `"last_read_offset":100`, end},
		{`"ahead_bytes":null`, `"ahead_bytes":0`, end},
		{`"frontier_offset":null`, `"frontier_offset":100`, end},
	} {
		checkSessionProjection(t, strings.Replace(row, tc.old, tc.replace, 1), end+","+cached, tc.want)
	}
	checkSessionProjection(t, row, cached, "")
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

func TestSessionProjectionPlexViewer(t *testing.T) {
	plex := withFields(plexDTO, `"player_label":"Study TV"`)
	const shared = `"torrent_shared":true`
	const name = `"viewer_label":"L’été_2"`
	named := withFields(plex, name)
	both := withFields(named, shared)
	checkSessionProjection(t, activitySession, both, both)
	checkSessionProjection(t, activitySession, withFields(plex, shared), plex)
	checkSessionProjection(t, strings.Replace(activitySession, "torrent", "usenet", 1), both, named)
	for _, row := range []string{
		strings.Replace(activitySession, "torrent", "unknown", 1),
		strings.Replace(activitySession, "true", "false", 1),
	} {
		checkSessionProjection(t, row, both, "")
	}
	for _, value := range []string{"false", "null", "1", `"true"`} {
		checkSessionProjection(t, activitySession, withFields(named, `"torrent_shared":`+value), named)
	}
	short := "fl_" + strings.Repeat("X_-3", 10) + "yz"
	for _, value := range []string{
		`"` + short + `A"`, `"Room` + short + `ATV"`,
		`null`, `42`, `true`, `{}`, `["name"]`, `""`, `" "`, `" guest"`, `"guest "`, `"guest\n"`,
		`"name@example.invalid"`, `"host.local"`, `"/private/path"`, `"192_0_2_1"`, `"127.0.0.1"`,
		`"2001:db8::1"`, `"prefixdeadbeefsuffix"`, `"Bearer_value"`, `"API_key"`, `"paſſword"`, `"tt1234567"`,
		`"UserToken"`, `"user_tracker"`, `"123"`, `"__"`, `"123456789"`, `"abcdefghijklmnopqrstuvwxyz"`,
		`"TV [1]"`, `"TV\u202e"`, `"TV\u0000"`, `"TV\ud800"`, `"` + strings.Repeat("é", 32) + `a"`,
	} {
		checkSessionProjection(t, activitySession, withFields(plex, `"viewer_label":`+value+","+shared), plex)
	}
	for _, label := range []string{short, "Ada", "A (2)", "Árvíz_2", "用户", strings.Repeat("é", 32)} {
		valid := withFields(plex, `"viewer_label":"`+label+`"`)
		checkSessionProjection(t, activitySession, valid, valid)
	}
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	body := withFields(base, `"sessions_visible":true,"sessions":[`+withFields(activitySession, both)+"]")
	got, ok := project([]byte(body), false, []string{"été_2"})
	if !ok || bytes.Contains(got, []byte("viewer_label")) || bytes.Contains(got, []byte("torrent_shared")) ||
		!bytes.Contains(got, []byte("Study TV")) {
		t.Fatal("configured secret must remove only the viewer and sharing flag")
	}
}

func TestSessionProjectionViewerBudget(t *testing.T) {
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":64`, 1)
	size := func(plex string) int {
		t.Helper()
		row := withFields(activitySession, plex)
		body := withFields(base, `"sessions_visible":true,"sessions":[`+strings.Repeat(row+",", 63)+row+"]")
		got, ok := project([]byte(body), false, nil)
		if !ok || len(body) > maxSourceBody {
			t.Fatal("invalid 64-session fixture")
		}
		return len(got)
	}
	full := withFields(plexDTO, `"viewer_label":"`+strings.Repeat("é", 32)+`","torrent_shared":true`)
	if growth := size(full) - size(plexDTO); growth != 64*104 {
		t.Fatalf("viewer metadata added %d bytes across 64 sessions", growth)
	}
}

var filePlaybackDTO = strings.Replace(plexDTO, `"plex"`, `"file_playback"`, 1)

func TestFilePlaybackProjection(t *testing.T) {
	paused := strings.Replace(filePlaybackDTO, "playing", "paused", 1)
	const labels = `"viewer_label":"Guest_2","player_label":"Study TV","torrent_shared":true`
	named := withFields(paused, labels)
	input := withFields(named, `"stream":[1,1,0,1.25,false],"artwork_key":"`+sampleArtworkKey+`","path":"private"`)
	want := withFields(named, `"video_decision":"directplay","audio_decision":"directplay","speed":1.25,"throttled":false`)
	checkSessionProjection(t, activitySession, input+`,"player_label":"Old device",`+activityDTO, want+","+activityDTO)
	checkSessionProjection(t, activitySession, filePlaybackDTO, filePlaybackDTO)
	checkSessionProjection(t, activitySession, withFields(paused, `"torrent_shared":true`), paused)
	checkSessionProjection(t, activitySession, withFields(paused, `"viewer_label":"API_key","player_label":"host.local","stream":[4,2,4,0,true]`), paused)
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	body := withFields(base, `"sessions_visible":true,"sessions":[`+withFields(activitySession, named)+"]")
	got, ok := project([]byte(body), false, []string{"Guest", "Study"})
	if !ok || !bytes.Contains(got, []byte(`"file_playback"`)) || bytes.Contains(got, []byte("_label")) || bytes.Contains(got, []byte("torrent_shared")) {
		t.Fatal("configured secrets must suppress both labels and the sharing flag")
	}
	if _, ok := project([]byte(strings.Replace(body, `"sessions_visible":true`, `"sessions_visible":false`, 1)), false, nil); ok {
		t.Fatal("accepted file playback with session visibility disabled")
	}
}

func TestFilePlaybackProjectionConflicts(t *testing.T) {
	named := withFields(filePlaybackDTO, `"viewer_label":"Guest"`)
	match := strings.TrimPrefix(named, `"file_playback":`)
	for _, row := range []string{
		strings.Replace(activitySession, "torrent", "usenet", 1),
		strings.Replace(activitySession, "torrent", "unknown", 1),
		strings.Replace(activitySession, `"confirmed":true`, `"confirmed":false`, 1),
	} {
		checkSessionProjection(t, row, named, "")
	}
	for _, extra := range []string{
		named + "," + plexDTO, named + `,"plex":null`, named + `,"PLEX":{}`,
		`"file_playback":[` + match + "," + match + "]",
		named + `,"FILE_PLAYBACK":{}`, plexDTO + `,"File_playback":null`,
		named + `,"Source":"usenet"`, named + `,"Confirmed":false`,
		withFields(named, `"Viewer_label":"Other"`), withFields(named, `"viewer_label":"Other"`),
		withFields(named, `"State":"paused"`), strings.Replace(named, "playing", "private", 1),
		strings.Replace(named, `"position_ms":0`, `"position_ms":3600001`, 1),
		strings.Replace(named, "3600000", "9007199254740992", 1), `"file_playback":null`,
	} {
		checkSessionProjection(t, activitySession, extra+`,"player_label":"Old device",`+stallsDTO, stallsDTO)
	}
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
	const visible = `"sessions_visible":true,"sessions":[`
	for _, alias := range []string{`"Sessions":[]`, `"Sessions_visible":false`, `"Open_sessions":0`} {
		checkProjection(t, base, visible+withFields(activitySession, named)+"],"+alias, visible+activitySession+"]")
	}
}

func TestFilePlaybackProjectionBudget(t *testing.T) {
	base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":64`, 1)
	label := strings.Repeat("é", 32)
	file := withFields(filePlaybackDTO, `"viewer_label":"`+label+`","player_label":"`+label+`","torrent_shared":true,"stream":[1,1,1,999.999,false]`)
	row := withFields(activitySession, file+","+activityDTO+","+stallsDTO)
	body := withFields(base, `"sessions_visible":true,"sessions":[`+strings.Repeat(row+",", 63)+row+"]")
	got, ok := project([]byte(body), false, nil)
	if !ok || len(body) > maxSourceBody || len(got) > maxSourceBody || bytes.Count(got, []byte(`"file_playback"`)) != 64 {
		t.Fatal("64 file observations did not fit the source body budget")
	}
}

func TestSessionProjectionPlexStream(t *testing.T) {
	for _, tc := range []struct{ stream, want string }{
		{"[2,3,0,1.25,false]", `"video_decision":"copy","audio_decision":"transcode","speed":1.25,"throttled":false`},
		{"[3,2,4,0,true]", `"video_decision":"transcode","audio_decision":"copy","subtitle_decision":"burn","speed":0,"throttled":true`},
		{"[1,1,2,null,null]", `"video_decision":"directplay","audio_decision":"directplay","subtitle_decision":"copy"`},
		{"[0,0,3,1000,null]", `"subtitle_decision":"transcode","speed":1000`},
		{"[0,0,0,null,false]", `"throttled":false`},
		{"[0,0,0,null,null]", ""},
	} {
		extra := withFields(plexDTO, `"stream":`+tc.stream+`,"speed":123,"track":"private"`)
		want := withFields(plexDTO, tc.want)
		checkSessionProjection(t, activitySession, extra, want)
		checkSessionProjection(t, strings.Replace(activitySession, "torrent", "usenet", 1), extra, want)
		checkSessionProjection(t, strings.Replace(activitySession, `"confirmed":true`, `"confirmed":false`, 1), extra, "")
	}
	for _, bad := range []string{
		"[2,3,4," + strings.Repeat(" ", 64) + "0,true]", "[2,3,4,1e-500,true]",
		"{}", "null", "[]", "[2,3,4,0]", "[2,3,4,0,false,1]", "[4,2,4,0,true]", "[1,4,4,0,true]",
		"[2,3,5,0,true]", "[2,-1,4,0,true]", "[2,3,null,1,true]", "[1,2,3,1e500,true]",
		"[1,2,3,1001,true]", "[1,2,3,-1,false]", "[1,2,3,0.0001,false]", "[2,3,4,1,0]",
		`["copy",2,3,0,true]`, `[1,2,3,"0",false]`, `[1,2,3,0,"true"]`,
		`[2,3,0,1,true],"StReAm":[2,2,0,1,true]`, `[2,3,0,1,true],"\u017ftream":null`,
	} {
		checkSessionProjection(t, activitySession, withFields(plexDTO, `"stream":`+bad), plexDTO)
	}
	checkSessionProjection(t, activitySession, withFields(plexDTO, `"stream":null,"stream":[2,3,4,1,true]`), "")
	checkSessionProjection(t, activitySession, withFields(plexDTO, `"stream":[2,3,4,1,true]`)+`,"PLEX":{}`, "")
}
