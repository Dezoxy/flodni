package daemon

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

const plexMissingFile = `{"ratingKey":"42","viewOffset":1000,"duration":60000,
 "Player":{"state":"playing","product":"Plex for Apple TV"},
 "TranscodeSession":{"videoDecision":"copy","audioDecision":"copy"},
 "Media":[{"id":11,"Part":[{"id":22,"decision":"transcode"}]}]}`

const plexLibraryItem = `{"ratingKey":"42","Media":[{"id":11,"Part":[{"id":22,"file":"/media/a/movie.mkv"}]}]}`

func TestDashboardPlexMetadataPlayback(t *testing.T) {
	var sessions atomic.Value
	var lookups atomic.Int32
	cfg, p, open := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/base/status/sessions":
			_, _ = io.WriteString(w, sessions.Load().(string))
		case "/base/library/metadata/42":
			lookups.Add(1)
			if r.Method != http.MethodGet || r.Header.Get("X-Plex-Token") != "fixture" || r.Header.Get("Accept") != "application/json" {
				t.Error("unexpected metadata request")
			}
			item := strings.Replace(plexLibraryItem, `"Media":[`, `"Media":[{"id":10,"Part":[{"id":21,"file":"/media/b/movie.mkv"}]},`, 1)
			_, _ = io.WriteString(w, plexPollBody(item))
		default:
			t.Error("unexpected endpoint")
		}
	})
	check := func(video, decision, client string, position int64, requests int32) {
		t.Helper()
		sessions.Store(plexPollBody(video))
		p.refresh(t.Context())
		got := p.snapshot()[(*open)[0]]
		if got.Decision != decision || got.PositionMS == nil || *got.PositionMS != position ||
			got.DurationMS == nil || *got.DurationMS != 60000 || got.State != "playing" || got.Client != client {
			t.Errorf("want %s at %d ms, got %+v", decision, position, got)
		}
		if n := lookups.Load(); n != requests {
			t.Errorf("metadata requests = %d, want %d", n, requests)
		}
	}
	// Plex can label the part transcode even when both streams are copied.
	check(plexMissingFile, "copy", "Plex for Apple TV", 1000, 1)
	seek := strings.NewReplacer("1000", "6000", "copy", "transcode").Replace(plexMissingFile)
	check(seek, "transcode", "Plex for Apple TV", 6000, 1)

	// A configuration reload must discard cached paths.
	reloaded := *cfg
	globalConfig.Store(&reloaded)
	web := strings.NewReplacer("Plex for Apple TV", "Plex Web", "copy", "transcode",
		`"42"`, "42", `"id":11`, `"id":"11"`, `"id":22`, `"id":"22"`).Replace(plexMissingFile)
	check(web, "transcode", "Plex Web", 1000, 2)

	if len(p.metadata.paths) != 1 || p.metadata.config != &reloaded {
		t.Fatal("expected a cached path for the current configuration")
	}
	*open = nil
	p.refresh(t.Context())
	if len(p.metadata.paths) != 0 || p.metadata.config != nil {
		t.Fatal("idle poll retained Plex paths or configuration")
	}
}

func TestDashboardPlexMetadataGuards(t *testing.T) {
	item := func(old, replacement string) string {
		return plexPollBody(strings.Replace(plexLibraryItem, old, replacement, 1))
	}
	video := func(old, replacement string) string {
		return plexPollBody(strings.Replace(plexMissingFile, old, replacement, 1))
	}
	valid := plexPollBody(plexLibraryItem)
	missing := plexPollBody(plexMissingFile)
	multiMedia := strings.Replace(plexMissingFile, `"Media":[`, `"Media":[{"id":10,"Part":[{"id":21}]},`, 1)
	multiPart := strings.Replace(plexMissingFile, `"Part":[`, `"Part":[{"id":21},`, 1)
	for _, tc := range []struct {
		name, sessions, metadata string
	}{
		{"missing rating key", video(`"ratingKey":"42",`, ""), ""},
		{"invalid rating key", video(`"42"`, `"../42"`), ""},
		{"missing media ID", video(`"id":11,`, ""), ""},
		{"missing part ID", video(`"id":22,`, ""), ""},
		{"multiple session media", video(`"Media":[`, `"Media":[{},`), ""},
		{"multiple session parts", video(`"Part":[`, `"Part":[{},`), ""},
		{"unmatched direct path", video(`"id":22`, `"id":22,"file":"/media/b/movie.mkv"`), ""},
		{"wrong item", missing, item(`"42"`, `"43"`)},
		{"wrong media", missing, item("11", "12")},
		{"wrong part", missing, item("22", "23")},
		{"duplicate item", missing, plexPollBody(plexLibraryItem, plexLibraryItem)},
		{"duplicate media", missing, item(`"Media":[`, `"Media":[{"id":11,"Part":[{"id":22,"file":"/media/b/movie.mkv"}]},`)},
		{"duplicate part", missing, item(`"Part":[`, `"Part":[{"id":22,"file":"/media/b/movie.mkv"},`)},
		{"duplicate field", missing, item(`"id":22`, `"ID":23,"id":22`)},
		{"basename only", missing, item("/media/a/movie.mkv", "movie.mkv")},
		{"unclean path", missing, item("/media/a/", "/media/b/../a/")},
		{"duplicate fallback", plexPollBody(plexMissingFile, plexMissingFile), valid},
		{"duplicate in multiple media", plexPollBody(plexMissingFile, multiMedia), valid},
		{"duplicate in multiple parts", plexPollBody(multiPart, plexMissingFile), valid},
		{"direct first", plexPollBody(plexPollVideo, plexMissingFile), valid},
		{"fallback first", plexPollBody(plexMissingFile, plexPollVideo), valid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, p, _ := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI == "/base/status/sessions" {
					_, _ = io.WriteString(w, tc.sessions)
					return
				}
				if tc.metadata == "" {
					t.Error("unexpected metadata lookup")
				}
				_, _ = io.WriteString(w, tc.metadata)
			})
			p.refresh(t.Context())
			if len(p.snapshot()) != 0 {
				t.Fatal("unsafe or ambiguous match")
			}
		})
	}
}

func TestDashboardPlexMetadataFailure(t *testing.T) {
	var lookups atomic.Int32
	var sessions atomic.Value
	_, p, open := plexPollSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "/base/status/sessions" {
			_, _ = io.WriteString(w, sessions.Load().(string))
			return
		}
		lookups.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	sessions.Store(plexPollBody(plexMissingFile, plexPollVideo))
	p.refresh(t.Context())
	if lookups.Load() != 1 || p.snapshot()[(*open)[0]].Decision != "directplay" {
		t.Fatal("metadata failure should leave direct playback intact")
	}

	// A direct path with the same IDs is ambiguous even if resolution fails.
	direct := strings.Replace(plexMissingFile, `"id":22`, `"id":22,"file":"/media/a/movie.mkv"`, 1)
	for _, body := range []string{plexPollBody(direct, plexMissingFile), plexPollBody(plexMissingFile, direct)} {
		sessions.Store(body)
		p.refresh(t.Context())
		if len(p.snapshot()) != 0 {
			t.Error("metadata failure allowed duplicate IDs to match")
		}
	}
}
