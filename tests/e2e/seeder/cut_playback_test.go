package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func clearCutEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"CAPACITY_CUT_HOLD_MS", "CAPACITY_CUT_PLAYBACK"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCutRejectsInvalidSettings(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct{ mode, hold, playback string }{
		{"mixed-cut", "-", "confirmed"},
		{"mixed-cut", "2000", "-"},
		{"mixed-cut", "", "confirmed"},
		{"mixed-cut", "4000", ""},
		{"mixed-cut", "2000", "Confirmed"},
		{"mixed-cut", "2000", "other"},
		{"mixed-cut", "3000", "confirmed"},
		{"mixed-cut", "+4000", "unconfirmed"},
		{"mixed-cut", "2000 ", "unconfirmed"},
		{"mixed-slow", "2000", "confirmed"},
		{"baseline", "4000", "confirmed"},
		{"matrix", "2000", "unconfirmed"},
	} {
		clearCutEnv(t)
		if tc.hold != "-" {
			t.Setenv("CAPACITY_CUT_HOLD_MS", tc.hold)
		}
		if tc.playback != "-" {
			t.Setenv("CAPACITY_CUT_PLAYBACK", tc.playback)
		}
		if _, err := readCapacity(ctx, tc.mode, "", ""); err == nil || err.Error() != "invalid cut settings" {
			t.Errorf("settings %+v returned %v", tc, err)
		}
	}
}

const cutMovie = "movies/Flodni_E2E_Capacity_D_2026_1080p_12345678.mkv"

func cutSnapshot(t *testing.T, confirmed bool, change func([]map[string]any)) string {
	t.Helper()
	rows := make([]map[string]any, 4)
	for i := range rows {
		rows[i] = map[string]any{
			"id": i + 1, "path": "/mnt/flodni-real/" + strings.Replace(cutMovie, "_D_", "_"+string(rune('A'+i))+"_", 1),
			"outcome": "open", "size": capacitySize, "reads": 48, "bytes_served": 6 << 20, "confirmed": false,
		}
	}
	rows[3]["confirmed"] = confirmed
	if change != nil {
		change(rows)
	}
	data, err := json.Marshal(map[string]any{"open": rows})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCutPlayback(t *testing.T) {
	for _, playback := range []string{"", "unconfirmed", "confirmed"} {
		t.Run(playback, func(t *testing.T) {
			clearCutEnv(t)
			if playback != "" {
				t.Setenv("CAPACITY_CUT_HOLD_MS", "2000")
				t.Setenv("CAPACITY_CUT_PLAYBACK", playback)
			}
			cfg, err := cutConfig("mixed-cut")
			if err != nil || cfg.hold != 2*time.Second || cfg.playback != playback {
				t.Fatal("wrong cut settings")
			}
			dir := t.TempDir()
			client := newPollClient()
			calls := 0
			client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if _, err := os.Stat(filepath.Join(dir, "viewer.cut")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("premature cut marker")
				}
				if calls == 2 {
					if r.Method != "POST" || r.URL.String() != "http://127.0.0.1:9080/plex/webhook" || r.Header.Get("Content-Type") != "application/json" {
						t.Fatal("unexpected webhook request")
					}
					var body struct {
						Event    string
						Metadata struct {
							LibrarySectionType string
							Media              []struct{ Part []struct{ File string } }
						}
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Event != "media.play" || body.Metadata.LibrarySectionType != "movie" ||
						len(body.Metadata.Media) != 1 || len(body.Metadata.Media[0].Part) != 1 || body.Metadata.Media[0].Part[0].File != "/data/"+cutMovie {
						t.Fatal("unexpected webhook payload")
					}
					return pollResponse(200, ""), nil
				}
				if r.Method != "GET" || r.URL.String() != "http://127.0.0.1:9080/api/sessions?outcome=open" {
					t.Fatal("unexpected evidence request")
				}
				return pollResponse(200, cutSnapshot(t, calls == 3, nil)), nil
			})
			if err := cfg.prepare(t.Context(), client, dir, cutMovie); err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"": 0, "unconfirmed": 1, "confirmed": 3}
			if calls != want[playback] {
				t.Fatalf("unexpected call count %d", calls)
			}
			for marker, value := range map[string]string{"viewer.cut": "2000 " + playback, "viewer.confirmed": "1"} {
				content, err := os.ReadFile(filepath.Join(dir, marker))
				if playback == "" || (marker == "viewer.confirmed" && playback != "confirmed") {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatal("unexpected marker")
					}
				} else if err != nil || string(content) != value {
					t.Fatal("missing or incorrect marker")
				}
			}
		})
	}
}

func TestCutRejectsAmbiguousEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		call, status int
		change       func([]map[string]any)
	}{
		{"stale confirmation", 1, 200, func(r []map[string]any) { r[3]["confirmed"] = true }},
		{"missing flag", 1, 200, func(r []map[string]any) { delete(r[3], "confirmed") }},
		{"closed", 1, 200, func(r []map[string]any) { r[3]["outcome"] = "served" }},
		{"no reads", 1, 200, func(r []map[string]any) { r[3]["reads"] = 0 }},
		{"no bytes", 1, 200, func(r []map[string]any) { r[3]["bytes_served"] = 0 }},
		{"wrong file", 1, 200, func(r []map[string]any) { r[3]["path"] = "/private/" + cutMovie }},
		{"wrong size", 1, 200, func(r []map[string]any) { r[3]["size"] = 1 }},
		{"duplicate file", 1, 200, func(r []map[string]any) { r[0]["path"] = r[3]["path"] }},
		{"missing ID", 1, 200, func(r []map[string]any) { delete(r[3], "id") }},
		{"duplicate ID", 3, 200, func(r []map[string]any) { r[1]["id"] = 4 }},
		{"new session", 3, 200, func(r []map[string]any) { r[3]["id"] = 5 }},
		{"unmatched", 3, 200, func(r []map[string]any) { r[3]["confirmed"] = false; r[1]["confirmed"] = true }},
		{"redirect", 2, 307, nil},
		{"webhook error", 2, 500, nil},
		{"transport", 2, 0, nil},
		{"stuck", 2, -1, nil},
		{"oversize", 3, 200, nil},
		{"duplicate list", 1, 200, nil},
		{"duplicate flag", 3, 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				calls := 0
				client := newPollClient()
				client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls != tc.call {
						return pollResponse(200, cutSnapshot(t, false, nil)), nil
					}
					switch tc.status {
					case -1:
						<-r.Context().Done()
						return nil, r.Context().Err()
					case 0:
						return nil, errors.New("private transport detail")
					case 200:
						body := cutSnapshot(t, calls == 3, tc.change)
						switch tc.name {
						case "oversize":
							body += strings.Repeat(" ", 256<<10)
						case "duplicate list":
							body = `{"open":[],` + body[1:]
						case "duplicate flag":
							body = strings.Replace(body, `"confirmed":true`, `"Confirmed":false,"confirmed":true`, 1)
						}
						return pollResponse(200, body), nil
					default:
						res := pollResponse(tc.status, "private response")
						res.Header = http.Header{"Location": []string{"/elsewhere"}}
						return res, nil
					}
				})
				cfg := cutOptions{hold: 4 * time.Second, playback: "confirmed"}
				err := cfg.prepare(t.Context(), client, dir, cutMovie)
				if err == nil || calls != tc.call || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), filepath.Base(cutMovie)) {
					t.Fatal("accepted invalid evidence, retried or leaked detail")
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatal("marker on failed validation")
				}
			})
		})
	}
}

func TestCutRefusesStaleMarkersAndWrongFixture(t *testing.T) {
	for _, marker := range []string{"viewer.cut", "viewer.confirmed", "viewer.seek", ""} {
		dir, name := t.TempDir(), cutMovie
		if marker == "" {
			name = strings.Replace(name, "_D_", "_C_", 1)
		} else if err := writeAtomic(filepath.Join(dir, marker), "1"); err != nil {
			t.Fatal(err)
		}
		client := newPollClient()
		client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("sent a request for stale or invalid input")
			return nil, nil
		})
		cfg := cutOptions{hold: 4 * time.Second, playback: "unconfirmed"}
		if err := cfg.prepare(t.Context(), client, dir, name); err == nil || strings.Contains(err.Error(), name) {
			t.Fatal("stale marker or wrong fixture accepted or leaked")
		}
	}
}

func TestCutCancelledDuringConfirmation(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newPollClient()
	calls := 0
	client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 3 {
			cancel()
		}
		return pollResponse(200, cutSnapshot(t, calls == 3, nil)), nil
	})
	cfg := cutOptions{hold: 2 * time.Second, playback: "confirmed"}
	if err := cfg.prepare(ctx, client, dir, cutMovie); err == nil || calls != 3 {
		t.Fatal("ignored parent cancellation")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("marker after cancellation")
	}
}
