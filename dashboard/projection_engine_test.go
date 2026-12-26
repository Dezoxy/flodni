package main

import (
	"fmt"
	"strings"
	"testing"
)

const visibleEngine = `"sessions_visible":true,"sessions":[]`
const waitDTO = `{"waiters":1,"acquired_total":0,"cancelled_total":3,"timeout_total":2,"wait_ms_total":9007199254740991}`
const minuteDTO = `[160000,null,null,null,null,null,null],[100000,60000,0,null,0,1,0],[10000,90000,64,1073741824,2,0,1]`
const engineDTO = `"engine_health":{"age_ms":10000,
"memory":{"readahead_payload_bytes":1,"readahead_active_bytes":1,"readahead_buffer_bytes":2,
"readahead_pool_bytes":0,"readahead_copy_bytes":0,"readahead_budget_bytes":10,
"piece_complete_bytes":1,"piece_partial_bytes":1,"piece_complete_capacity_bytes":2,
"piece_partial_capacity_bytes":2,"piece_free_bytes":0,"piece_stranded_bytes":0,"piece_budget_bytes":1,
"piece_pressure":1,"piece_trimmed_bytes_total":1,"warmup_write_bytes":0,
"demand_loan_bytes":0,"pump_loan_bytes":1,"prefetch_loan_bytes":1},
"fetch":{"ahead_in_flight":0,"direct_in_flight":1,"subtitle_in_flight":0,"initial_total":10,"retry_total":1},
"data_slot":` + waitDTO + `,"wake_lifecycle":` + waitDTO + `,"history":[` + minuteDTO + `]}`

func TestProjectionEngineHealth(t *testing.T) {
	checkProjection(t, coreJSON, engineDTO, "")
	checkProjection(t, bridgeJSON, engineDTO, "")
	hidden := `"sessions_visible":false,"sessions":[]`
	checkProjection(t, coreJSON, hidden+","+engineDTO, hidden)
	base := withFields(coreJSON, visibleEngine)
	checkProjection(t, base, strings.ReplaceAll(engineDTO, "{", `{"title":"private","url":"private",`), engineDTO)
	var rows []string
	for i := 59; i >= 0; i-- {
		rows = append(rows, fmt.Sprintf("[%d,null,1,null,1,null,null]", i*60000+59999))
	}
	for _, history := range []string{"", strings.Join(rows, ","),
		`[100000,null,1,0,0,null,null],[40000,59999,null,null,null,0,9007199254740991]`} {
		good := strings.Replace(engineDTO, minuteDTO, history, 1)
		checkProjection(t, base, good, good)
	}
	over := strings.Join(rows, ",") + ",[10000,null,0,null,0,null,null]"
	checkProjection(t, base, strings.Replace(engineDTO, minuteDTO, over, 1), "")
	for _, age := range []string{"45000", "45001"} {
		extra := strings.NewReplacer(minuteDTO, "", `"age_ms":10000`, `"age_ms":`+age).Replace(engineDTO)
		want := extra
		if age == "45001" {
			want = ""
		}
		checkProjection(t, base, extra, want)
	}
}

func TestProjectionEngineHealthIsolated(t *testing.T) {
	base := withFields(coreJSON, visibleEngine+","+ioDTO)
	for _, tc := range []struct{ old, bad string }{
		{`"piece_pressure":1`, `"piece_pressure":2`},
		{`"piece_free_bytes":0,`, ""},
		{`"waiters":1`, `"waiters":1,"waiters":1`},
		{`"retry_total":1`, `"retry_total":null`},
		{`"ahead_in_flight":0`, `"ahead_in_flight":"private"`},
		{"9007199254740991", "9007199254740992"},
		{waitDTO, "null"}, {minuteDTO, "null"},
		{minuteDTO, `[10000,null,0,null,0,null,null,"private"]`},
		{minuteDTO, `[10000,null,0,null,0,null]`},
		{minuteDTO, `[3600000,null,0,null,0,null,null]`},
		{minuteDTO, `[9999,null,0,null,0,null,null]`},
		{minuteDTO, `[10000,1,0,null,0,0,0]`},
		{minuteDTO, `[10000,null,0,0,0,null,null]`},
		{minuteDTO, `[10000,null,null,null,0,null,null]`},
		{minuteDTO, `[10000,null,1,null,null,null,null]`},
		{minuteDTO, `[10000,null,0,null,0,0,null]`},
		{minuteDTO, `[10000,null,1,0,0,null,null],[10000,null,1,0,0,null,null]`},
		{`64,1073741824,2`, `65,1073741824,2`},
		{`64,1073741824,2`, `1,1073741824,2`},
		{`64,1073741824,2`, `1,1073741825,0`},
		{`90000,64`, `90001,64`}, {`90000,64`, `89998,64`}, {`90000,64`, `0,64`},
		{`2,0,1]`, `2,0,null]`}, {`2,0,1]`, `2,-1,0]`}, {`2,0,1]`, `2,0.5,0]`},
		{`2,0,1]`, `2,9007199254740992,0]`},
	} {
		checkProjection(t, base, strings.Replace(engineDTO, tc.old, tc.bad, 1), "")
	}
}
