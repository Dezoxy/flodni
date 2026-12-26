package main

import (
	"fmt"
	"strings"
	"testing"
)

const visibleHistory = `"sessions_visible":true,"sessions":[]`
const dailyPlay = `["2028-02-29","v2028.2.0",10,1,1,6,2,2,5,3,4,3,5400]`
const recentPlay = `["2028-02-29T04:02Z","v2028.2.0","served",1,1,1500]`
const missedStart = `["2028-02-29T05:10Z","v2028.2.0","failed_start",1,null,null]`

func playHistory(daily, recent string) string {
	return `"playback_history":{"schema":1,"today":"2028-03-01","degraded":false,"truncated":false,"daily":[` + daily + `],"incidents":[` + recent + `]}`
}

func TestPlaybackHistoryProjection(t *testing.T) {
	const interruption = `["2028-02-29T04:30Z","v2028.2.0","interrupted",1,1,2400]`
	history := playHistory(dailyPlay, recentPlay+","+recentPlay+","+interruption+","+missedStart)
	checkProjection(t, coreJSON, history, "")
	checkProjection(t, bridgeJSON, history, "")
	hidden := strings.Replace(visibleHistory, "true", "false", 1)
	checkProjection(t, coreJSON, hidden+","+history, hidden)
	for _, valid := range []string{
		history, playHistory("", ""), strings.ReplaceAll(history, "v2028.2.0", "dev"),
		strings.ReplaceAll(history, "false", "true"),
		strings.ReplaceAll(history, "2028-02-29", "2028-02-01"),
		strings.NewReplacer("5400", "9007199254740991", "2400", "9007199254737991").Replace(history),
		strings.ReplaceAll(history, "v2028.2.0", "v2026.12.4294967295"),
	} {
		checkProjection(t, coreJSON, visibleHistory+","+valid, visibleHistory+","+valid)
	}
	for _, tc := range [][2]string{
		{`"schema":1`, `"schema":2`}, {`"schema":1`, `"schema":1,"schema":1`},
		{`"degraded":false`, `"degraded":0`}, {`"truncated":false`, `"truncated":null`},
		{`"today"`, `"title":"private","today"`}, {"2028-03-01", "2028-02-30"},
		{"2028-02-29", "2028-01-31"}, {"2028-02-29", "2028-03-02"}, {"2028-02-29", "2027-02-29"},
		{"T04:02Z", "T24:02Z"}, {"T04:02Z", "T04:02:00Z"}, {"T04:02Z", "T04:02+00:00"},
		{"v2028.2.0", "v2028.2.00"}, {"v2028.2.0", "v2028.13.1"}, {"v2028.2.0", "dev-private"},
		{"failed_start", "private"}, {"1,null,null", "0,null,null"}, {"1,null,null", "1,null,0"},
		{"1,1,1500", "0,0,0"}, {"1,1,1500", "1,1,1500,0"}, {"1,1,1500", "1,1,-1"},
		{"6,2,2,5", "6,2,2,10"},
		{recentPlay, strings.Replace(recentPlay, "v2028.2.0", "dev", 1)},
		{"1,1,1500", "1,1,3000"}, {"1,1,1500", "4,1,1500"},
		{"10,1,1", "9,1,1"}, {"6,2,2,5", "6,2,7,5"}, {"6,2,2,5", "6,2,2,1"},
		{"3,4,3,5400", "2,3,1,5400"}, {"3,4,3,5400", "2,3,3,9007199254740992"},
		{"3,4,3,5400", "2,4294967296,3,5400"}, {"5400", "true"}, {"5400", "5.5"},
		{dailyPlay, dailyPlay + "," + dailyPlay}, {dailyPlay, dailyPlay + "," + strings.Replace(dailyPlay, "v2028.2.0", "dev", 1)},
		{recentPlay + "," + recentPlay, missedStart + "," + recentPlay}, {dailyPlay, "null"},
		{"[" + dailyPlay + "]", "null"}, {"[" + dailyPlay + "]", "{}"},
	} {
		t.Run(tc[0], func(t *testing.T) {
			bad := strings.ReplaceAll(history, tc[0], tc[1])
			if bad == history {
				t.Fatal("fixture replacement missed")
			}
			checkProjection(t, coreJSON, visibleHistory+","+bad, visibleHistory)
		})
	}
}

func TestPlaybackHistoryIncidentSubsets(t *testing.T) {
	daily := `["2028-02-29","v2028.2.0",2,0,0,2,0,2,2,1,2,1,1500]`
	clean := strings.Replace(recentPlay, "1,1,1500", "0,1,1500", 1)
	for _, incident := range []string{clean, strings.Replace(recentPlay, "1,1,1500", "1,null,null", 1)} {
		checkProjection(t, coreJSON, visibleHistory+","+playHistory(daily, incident), visibleHistory)
	}
}

func TestPlaybackHistoryRemainder(t *testing.T) {
	const twoStarts = `["2028-02-29","v2028.2.0",2,2,0,0,0,0,0,0,2,0,0]`
	twoReads := strings.Replace(missedStart, "1,null,null", "2,null,null", 1)
	for _, tc := range []struct{ daily, incidents string }{
		{twoStarts, twoReads},
		{`["2028-02-29","v2028.2.0",10,1,1,6,2,2,5,2,4,3,5400]`, recentPlay + "," + recentPlay},
		{`["2028-02-29","v2028.2.0",2,0,0,2,0,2,2,2,2,2,3001]`, recentPlay + "," + recentPlay},
	} {
		history := playHistory(tc.daily, tc.incidents)
		for _, mode := range []string{"truncated", "degraded"} {
			partial := strings.Replace(history, `"`+mode+`":false`, `"`+mode+`":true`, 1)
			checkProjection(t, coreJSON, visibleHistory+","+partial, visibleHistory)
		}
	}
	partial := playHistory(twoStarts, missedStart)
	checkProjection(t, coreJSON, visibleHistory+","+partial, visibleHistory)
	partial = strings.Replace(partial, `"truncated":false`, `"truncated":true`, 1)
	checkProjection(t, coreJSON, visibleHistory+","+partial, visibleHistory+","+partial)
	complete := playHistory(twoStarts, missedStart+","+missedStart)
	checkProjection(t, coreJSON, visibleHistory+","+complete, visibleHistory+","+complete)
}

func TestPlaybackHistoryLimits(t *testing.T) {
	maxCount := `["2028-03-01","dev",4294967295,0,0,4294967295,0,0,0,0,0,0,0]`
	valid := visibleHistory + "," + playHistory(maxCount, "")
	checkProjection(t, coreJSON, valid, valid)
	checkProjection(t, coreJSON, strings.ReplaceAll(valid, "4294967295", "4294967296"), visibleHistory)
	var rows []string
	for i := 10; i < 51; i++ {
		rows = append(rows, fmt.Sprintf(`["2028-02-29","v2028.2.%d",1,0,0,1,0,0,1,0,0,0,0]`, i))
	}
	rows[0] = `["2028-02-29","v2028.2.10",32,0,0,32,0,32,32,32,32,32,48000]`
	row := strings.Replace(recentPlay, "v2028.2.0", "v2028.2.10", 1)
	recent := strings.Repeat(row+",", 31) + row
	first := strings.Join(rows[:40], ",")
	maximum := visibleHistory + "," + playHistory(first, recent)
	checkProjection(t, coreJSON, maximum, maximum)
	for _, invalid := range []string{playHistory(first+","+rows[40], recent), playHistory(first, recent+","+row)} {
		checkProjection(t, coreJSON, visibleHistory+","+invalid, visibleHistory)
	}
}
