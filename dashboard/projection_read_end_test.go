package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLastReadEndProjectionHTTP(t *testing.T) {
	const session = `{"title":"Test","source":"torrent","size_bytes":10,"bytes_served":100,"reads":4,
  "failed_reads":0,"stalls":0,"stalls_after_seek":0,"max_stall_ms":0,"confirmed":false,
  "session_age_seconds":1,"first_byte_ms":null,"ahead_bytes":null,"player_offset":1,
  "frontier_offset":9,"last_read_offset":2,"peers":null,"seeders":null,"rate_bps":null}`
	for _, tc := range []struct{ name, source, offset, end, want string }{
		{"read", "torrent", "2", "6", "6"},
		{"zero", "torrent", "0", "0", "0"},
		{"at offset", "torrent", "2", "2", "2"},
		{"at EOF", "torrent", "2", "10", "10"},
		{"before start", "torrent", "2", "1", ""},
		{"past EOF", "torrent", "2", "11", ""},
		{"missing", "torrent", "2", "", ""},
		{"null", "torrent", "2", "null", ""},
		{"no offset", "torrent", "null", "5", ""},
		{"fraction", "torrent", "2", "5.5", ""},
		{"text", "torrent", "2", `"private"`, ""},
		{"usenet", "usenet", "2", "6", ""},
		{"unknown", "unknown", "2", "6", ""},
		{"hidden", "torrent", "2", "6", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetSources(t)
			row := strings.Replace(session, "torrent", tc.source, 1)
			row = strings.Replace(row, `"last_read_offset":2`, `"last_read_offset":`+tc.offset, 1)
			if tc.end != "" {
				row = withFields(row, `"last_read_end":`+tc.end)
			}
			visible := tc.name != "hidden"
			base := strings.Replace(coreJSON, `"open_sessions":0`, `"open_sessions":1`, 1)
			body := withFields(base, fmt.Sprintf(`"sessions_visible":%t,"sessions":[%s]`, visible, row))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/dashboard/v1" {
					t.Error("wrong Core route")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()
			configure(t, "CORE", server.URL, "fl_"+strings.Repeat("a", 43))
			response := viewer(t.Context(), configured(t), "/api/core")
			if strings.Contains(response.Body.String(), "private") {
				t.Fatal("invalid field leaked")
			}
			if !visible {
				if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "last_read_end") {
					t.Fatal("hidden session forwarded")
				}
				return
			}
			var got struct{ Sessions []fields }
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &got) != nil || len(got.Sessions) != 1 {
				t.Fatalf("invalid projection: HTTP %d", response.Code)
			}
			if end := string(got.Sessions[0]["last_read_end"]); end != tc.want {
				t.Errorf("end %q, want %q", end, tc.want)
			}
		})
	}
}
