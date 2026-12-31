package main

import (
	"fmt"
	"strings"
	"testing"
)

// Mirrors Core's TestTrafficHistoryWire. Combined delivery is rounded after
// summing byte deltas, so its value here differs from the sum of the rates.
const trafficRow = `[125,2500,10,20,10,2,4]`
const trafficDTO = `"traffic":{"age_ms":125,"interval_ms":2500,"torrent_bps":10,"usenet_bps":20,"delivery_bps":10,"torrent_delivery_bps":8,"usenet_delivery_bps":1,"ram_bps":2,"disk_bps":4,"fetch_bps":2,"history":[` + trafficRow + `]}`
const ioDTO = `"io":{"torrent_bytes":9007199254740991,"usenet_bytes":0,"torrent_delivery_bytes":7,
	"usenet_delivery_bytes":2,"ram_bytes":4,"disk_bytes":1,"fetch_bytes":2,"unknown_bytes":0,
	"downloaded_articles":1,"connected_sockets":2,"active_transfers":1,"usenet_disk_hits":2,
	"usenet_disk_misses":4,"usenet_ram_hits":5,"usenet_ram_misses":1,"usenet_served_bytes":9,
	"usenet_disk_bytes":3,"usenet_ram_bytes":2,"usenet_network_bytes":1}`
const filesystemDTO = `"filesystem":{"capacity_bytes":1024,"available_bytes":0,"free_bytes":2,"age_seconds":90}`

func TestProjectionAggregates(t *testing.T) {
	full := trafficDTO + "," + ioDTO + `,"cache":` + withFields(cacheDTO, filesystemDTO)
	for _, extra := range []string{"", trafficDTO, ioDTO, full} {
		checkProjection(t, coreJSON, extra, extra)
	}
	checkProjection(t, coreJSON, strings.ReplaceAll(full, "{", `{"path":"private","extra":123,`), full)
	checkProjection(t, coreJSON, `"traffic":null,"io":null`, "")
	checkProjection(t, bridgeJSON, full, "")
}

func TestProjectionDiskRoutes(t *testing.T) {
	const split = `"disk_routes":{"warmup_bps":1,"rolling_bps":3,"rolling_write_bps":0}`
	base := withFields(trafficDTO, `"route_history":[[125,2500,8,1,2,0,9,10,11,12,10,2,13,0,0,1,0]]`)
	for _, valid := range []string{
		split,
		`"disk_routes":{"warmup_bps":0,"rolling_bps":3,"rolling_write_bps":9007199254740991}`,
	} {
		full := withFields(base, valid)
		checkProjection(t, coreJSON, full, full)
		checkProjection(t, coreJSON, withFields(base, withFields(valid, `"path":"private"`)), full)
	}
	// The live split is independent of route history.
	only := withFields(trafficDTO, split)
	checkProjection(t, coreJSON, only, only)
	for _, tc := range []struct{ old, bad string }{
		{`"warmup_bps":1,`, ""}, {`"rolling_bps":3`, `"rolling_bps":null`},
		{`"rolling_bps":3`, `"rolling_bps":3,"rolling_bps":3`},
		{`"rolling_write_bps":0`, `"rolling_write_bps":-1`},
		{`"rolling_write_bps":0`, `"rolling_write_bps":0.5`},
		{`"rolling_write_bps":0`, `"rolling_write_bps":9007199254740992`},
		{`"rolling_bps":3`, `"rolling_bps":1`}, {`"rolling_bps":3`, `"rolling_bps":4`},
		{split, `"disk_routes":null`}, {split, `"disk_routes":[]`},
	} {
		checkProjection(t, coreJSON, withFields(base, strings.Replace(split, tc.old, tc.bad, 1)), base)
	}
}

func TestProjectionTrafficBounds(t *testing.T) {
	for _, tc := range []struct {
		age, interval int
		valid         bool
	}{{0, 1, true}, {6000, 6000, true}, {6001, 2000, false}, {0, 6001, false}, {0, 0, false}} {
		extra := strings.NewReplacer(`"age_ms":125`, fmt.Sprintf(`"age_ms":%d`, tc.age),
			`"interval_ms":2500`, fmt.Sprintf(`"interval_ms":%d`, tc.interval),
			`[125,2500,`, fmt.Sprintf(`[%d,%d,`, tc.age, tc.interval)).Replace(trafficDTO)
		if tc.valid {
			checkProjection(t, coreJSON, extra, extra)
		} else {
			checkProjection(t, coreJSON, extra, "")
		}
	}
	var rows strings.Builder
	for i := 255; i > 0; i-- {
		_, _ = fmt.Fprintf(&rows, "[%d,2000,0,0,0,0,0],", 625+i*2000)
	}
	full := strings.Replace(trafficDTO, trafficRow, rows.String()+trafficRow, 1)
	checkProjection(t, coreJSON, full, full)
	over := strings.Replace(full, `"history":[`, `"history":[[550000,2000,0,0,0,0,0],`, 1)
	checkProjection(t, coreJSON, over+","+ioDTO, ioDTO)
	archive := strings.Replace(trafficDTO, trafficRow, `[3599999,65999,9007199254740991,0,0,0,0],`+trafficRow, 1)
	checkProjection(t, coreJSON, archive, archive)
}

func TestProjectionIsolatesBadTraffic(t *testing.T) {
	for _, tc := range []struct{ old, bad string }{
		{`"fetch_bps":2,`, ""},
		{`"disk_bps":4`, `"disk_bps":4,"disk_bps":4`},
		{`"torrent_delivery_bps":8`, `"torrent_delivery_bps":null`},
		{`"usenet_delivery_bps":1`, `"usenet_delivery_bps":9007199254740992`},
		{trafficRow, ""}, {trafficRow, "null"}, {trafficRow, `[125,2500,10,20,10,2]`},
		{trafficRow, `[125,2500,10,20,10,2,4,"private"]`},
		{trafficRow, `[2625,2000,null,0,0,0,0],` + trafficRow},
		{trafficRow, `[2625,2000,"0",0,0,0,0],` + trafficRow},
		{trafficRow, `[2625,2000,-1,0,0,0,0],` + trafficRow},
		{trafficRow, `[2625,2000,9007199254740992,0,0,0,0],` + trafficRow},
		{trafficRow, `[3600000,2000,0,0,0,0,0],` + trafficRow},
		{trafficRow, `[3599999,66000,0,0,0,0,0],` + trafficRow},
		{trafficRow, `[2625,0,0,0,0,0,0],` + trafficRow},
		{trafficRow, `[2624,2000,0,0,0,0,0],` + trafficRow},
		{trafficRow, `[125,2000,0,0,0,0,0],` + trafficRow},
		{trafficRow, `[124,2000,0,0,0,0,0],` + trafficRow},
	} {
		checkProjection(t, coreJSON, strings.Replace(trafficDTO, tc.old, tc.bad, 1)+","+ioDTO, ioDTO)
	}
	for i := range 7 {
		values := strings.Split(strings.Trim(trafficRow, "[]"), ",")
		values[i] = "3"
		bad := strings.Replace(trafficDTO, trafficRow, "["+strings.Join(values, ",")+"]", 1)
		checkProjection(t, coreJSON, bad+","+ioDTO, ioDTO)
	}
}

func TestProjectionIsolatesBadIO(t *testing.T) {
	for _, tc := range []struct{ old, bad string }{
		{`"unknown_bytes":0,`, ""},
		{`"active_transfers":1`, `"active_transfers":-1`},
		{`"usenet_network_bytes":1`, `"usenet_network_bytes":0.5`},
		{`"connected_sockets":2`, `"connected_sockets":null`},
		{`"downloaded_articles":1`, `"downloaded_articles":1,"downloaded_articles":1`},
		{"9007199254740991", "9007199254740992"},
	} {
		checkProjection(t, coreJSON, strings.Replace(ioDTO, tc.old, tc.bad, 1)+","+trafficDTO, trafficDTO)
	}
}

func TestProjectionIsolatesBadFilesystem(t *testing.T) {
	for _, tc := range []struct{ old, bad string }{
		{`"age_seconds":90`, `"age_seconds":91`},
		{`"capacity_bytes":1024`, `"capacity_bytes":1`},
		{`"available_bytes":0`, `"available_bytes":3`},
		{`"free_bytes":2,`, ""},
		{`"free_bytes":2`, `"free_bytes":null`},
	} {
		extra := withFields(cacheDTO, strings.Replace(filesystemDTO, tc.old, tc.bad, 1))
		checkProjection(t, coreJSON, `"cache":`+extra, `"cache":`+cacheDTO)
	}
}

func TestProjectionFilesystemRequiresVerifiedVolumeAndPositiveCapacity(t *testing.T) {
	unverified := strings.Replace(cacheDTO, `"startup_verified":true`, `"startup_verified":false`, 1)
	checkProjection(t, coreJSON, `"cache":`+withFields(unverified, filesystemDTO), `"cache":`+unverified)

	const empty = `"filesystem":{"capacity_bytes":0,"available_bytes":0,"free_bytes":0,"age_seconds":0}`
	checkProjection(t, coreJSON, `"cache":`+withFields(cacheDTO, empty), `"cache":`+cacheDTO)
	full := `"cache":` + withFields(cacheDTO, strings.Replace(empty, `"capacity_bytes":0`, `"capacity_bytes":1`, 1))
	checkProjection(t, coreJSON, full, full)
}

func TestProjectionRouteHistory(t *testing.T) {
	// All three delivery totals are independently rounded down. The older
	// interval exercises the maximum three-byte discrepancy on both splits.
	const recent = `[125,2500,8,1,2,0,9,10,11,12,10,2,13,0,0,1,0]`
	const older = `[2625,10000,7,7,1,1,0,0,0,0,0,0,0,1,1,1,1]`
	base := strings.Replace(trafficDTO, trafficRow, `[2625,10000,0,0,15,1,1],`+trafficRow, 1)
	withRoutes := func(rows string) string {
		return withFields(base, `"route_history":[`+rows+`]`)
	}
	for _, rows := range []string{
		older + "," + recent, "null," + recent,
		older + "," + strings.Replace(recent, ",13,", ",9007199254740991,", 1),
	} {
		full := withRoutes(rows)
		checkProjection(t, coreJSON, full, full)
	}
	for _, rows := range []string{"", recent, older + ",null", older + "," + older + "," + recent,
		older + `,[125,2500,8,1,2,0,9,10,11,12,10,2,13,0,0,1]`,
		older + `,[125,2500,8,1,2,0,9,10,11,12,10,2,13,0,0,1,0,0]`,
	} {
		checkProjection(t, coreJSON, withRoutes(rows), base)
	}
	for _, tc := range []struct{ old, bad string }{
		{"2625,", "2626,"}, {",10000,", ",10001,"},
		{",7,7,", ",6,7,"}, {",7,7,", ",9,7,"},
		{",1,1,0,0,", ",1,0,0,0,"}, {",1,1,1,1]", ",1,1,1,0]"},
		{",8,1,2,", ",9,1,2,"}, {",8,1,2,", ",8,2,2,"}, {",8,1,2,", ",8,1,1,"},
		{",2,0,9,", ",2,1,9,"}, {",0,0,1,0]", ",0,0,2,0]"},
		{",12,10,2,", ",11,10,2,"},
		{",13,", ",null,"}, {",13,", ",-1,"}, {",13,", ",0.1,"}, {",13,", `,"private",`},
		{",13,", ",9007199254740992,"},
	} {
		t.Run(tc.bad, func(t *testing.T) {
			bad := strings.Replace(older+","+recent, tc.old, tc.bad, 1)
			checkProjection(t, coreJSON, withRoutes(bad), base)
		})
	}
}
