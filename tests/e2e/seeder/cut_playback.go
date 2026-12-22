package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type cutOptions struct {
	hold     time.Duration
	playback string
}

func cutConfig(mode string) (cutOptions, error) {
	ms, hasHold := os.LookupEnv("CAPACITY_CUT_HOLD_MS")
	playback, hasPlayback := os.LookupEnv("CAPACITY_CUT_PLAYBACK")
	if !hasHold && !hasPlayback {
		return cutOptions{hold: 2 * time.Second}, nil
	}
	if mode != "mixed-cut" || (ms != "2000" && ms != "4000") || (playback != "confirmed" && playback != "unconfirmed") {
		return cutOptions{}, errors.New("invalid cut settings")
	}
	hold := 2 * time.Second
	if ms == "4000" {
		hold = 4 * time.Second
	}
	return cutOptions{hold, playback}, nil
}

var cutFixture = regexp.MustCompile(`^movies/Flodni_E2E_Capacity_D_2026_1080p_[0-9a-f]{8}\.mkv$`)

// encoding/json otherwise lets a later field replace evidence, including
// a second spelling of the same key with different capitalization.
func cutObject(body []byte, target any) bool {
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		key = strings.ToLower(key)
		if err != nil || !ok || seen[key] || d.Decode(new(json.RawMessage)) != nil {
			return false
		}
		seen[key] = true
	}
	return json.Unmarshal(body, target) == nil
}

// The session registry uses the physical stub path. Match the exact file
// already opened and checked by D, never just a title or a hash suffix.
func cutSession(ctx context.Context, client *http.Client, name string, confirmed bool) uint64 {
	var snapshot struct {
		Open []json.RawMessage
	}
	body := pollBody(ctx, client, "/api/sessions?outcome=open", 256<<10)
	if !cutObject(body, &snapshot) || len(snapshot.Open) != 4 {
		return 0
	}
	seen := make(map[uint64]bool)
	var id uint64
	for _, row := range snapshot.Open {
		var s struct {
			ID            uint64
			Path, Outcome string
			Size, Reads   int64
			BytesServed   int64 `json:"bytes_served"`
			Confirmed     *bool
		}
		if !cutObject(row, &s) || s.ID == 0 || seen[s.ID] || s.Outcome != "open" {
			return 0
		}
		seen[s.ID] = true
		if filepath.Base(s.Path) != filepath.Base(name) {
			continue
		}
		if id != 0 || s.Path != "/mnt/flodni-real/"+name || s.Size != capacitySize || s.Reads <= 0 ||
			s.BytesServed < capacityPrefix*capacityChunk || s.Confirmed == nil || *s.Confirmed != confirmed {
			return 0
		}
		id = s.ID
	}
	return id
}

func cutPlay(ctx context.Context, client *http.Client, name string) bool {
	body, err := json.Marshal(map[string]any{
		"event": "media.play",
		"Metadata": map[string]any{
			"title": "Flodni E2E Capacity D", "year": 2026, "librarySectionType": "movie",
			"Media": []any{map[string]any{"Part": []any{map[string]string{"file": "/data/" + name}}}},
		},
	})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:9080/plex/webhook", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	return resp.Body.Close() == nil && resp.StatusCode == http.StatusOK
}

// Called with all readers waiting at the prefix barrier. Core confirms a
// matched session synchronously, but also returns 200 for unmatched events.
func (cfg cutOptions) prepare(ctx context.Context, client *http.Client, out, name string) error {
	if cfg.playback == "" {
		return nil
	}
	if !cutFixture.MatchString(name) {
		return errors.New("invalid cut fixture")
	}
	for _, marker := range []string{"viewer.cut", "viewer.confirmed", "viewer.seek"} {
		if _, err := os.Lstat(filepath.Join(out, marker)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("stale cut marker")
		}
	}
	if client == nil {
		client = newPollClient()
	}
	id := cutSession(ctx, client, name, false)
	if id == 0 || ctx.Err() != nil {
		return errors.New("cut session unavailable")
	}
	if cfg.playback == "confirmed" {
		if !cutPlay(ctx, client, name) || ctx.Err() != nil || cutSession(ctx, client, name, true) != id || ctx.Err() != nil {
			return errors.New("cut confirmation failed")
		}
		if err := writeAtomic(filepath.Join(out, "viewer.confirmed"), "1"); err != nil {
			return errors.New("confirmation marker failed")
		}
	}
	if err := writeAtomic(filepath.Join(out, "viewer.cut"), fmt.Sprintf("%d %s", cfg.hold.Milliseconds(), cfg.playback)); err != nil {
		return errors.New("cut marker failed")
	}
	return nil
}
