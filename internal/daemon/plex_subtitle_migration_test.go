package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flodni/internal/catalog/mediaserver"
	"flodni/internal/config"
	"flodni/internal/library"
)

func TestStartSubtitleMigrationPauseConfig(t *testing.T) {
	for _, prefix := range []string{"FLODNI_", "TIRAMISU_", "GOSTREAM_", ""} {
		t.Setenv(prefix+"PLEX_URL", "")
		t.Setenv(prefix+"PLEX_TOKEN", "")
	}
	for _, tt := range []struct {
		name        string
		hide, pause bool
	}{
		{name: "default runs", hide: true},
		{name: "pause hiding", hide: true, pause: true},
		{name: "pause restoring", pause: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			journal := filepath.Join(root, "plex-subtitle-migration.jsonl")
			before := fmt.Appendf(nil, "{\"version\":1,\"hide\":%t}\n"+
				"{\"key\":42,\"state\":\"intent\",\"baseline\":2}\n"+
				"{\"key\":42,\"state\":\"submitted\"}\n", !tt.hide)
			if tt.pause {
				if err := os.WriteFile(journal, before, 0600); err != nil {
					t.Fatal(err)
				}
			}

			var migrationRequests, refreshRequests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/library/sections/1/refresh":
					refreshRequests.Add(1)
					w.WriteHeader(http.StatusOK)
				case "/identity":
					migrationRequests.Add(1)
					_, _ = io.WriteString(w, `<MediaContainer machineIdentifier="fixture-server"/>`)
				case "/library/sections/1/all":
					migrationRequests.Add(1)
					_, _ = io.WriteString(w, `<MediaContainer size="0" totalSize="0"/>`)
				default:
					migrationRequests.Add(1)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			pause := ""
			if tt.pause {
				pause = `"pause_plex_subtitle_migration":true,`
			}
			body := fmt.Appendf(nil, `{%s"hide_embedded_subtitles":%t,"plex":{"url":%q,"token":"fixture-token","library_id":1}}`,
				pause, tt.hide, srv.URL)
			configPath := filepath.Join(root, "config.json")
			if err := os.WriteFile(configPath, body, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MKV_PROXY_CONFIG_PATH", configPath)
			cfg := loadCfg(t)
			if cfg.Plex.URL != srv.URL || cfg.Plex.Token != "fixture-token" {
				t.Fatal("Plex environment overrides replaced the test server configuration")
			}

			var paused, complete atomic.Bool
			log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{
				ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
					if attr.Key == slog.MessageKey {
						switch attr.Value.String() {
						case "[Plex subtitles] automatic migration paused by config":
							paused.Store(true)
						case "[Plex subtitles] migration pass complete":
							complete.Store(true)
						}
					}
					return attr
				},
			}))
			stop := make(chan struct{})
			defer close(stop)
			mount := newSubtitleMount(cfg.HideEmbeddedSubtitles, stop)
			if (mount != nil) != tt.hide {
				t.Fatalf("subtitle mount active = %t, want %t", mount != nil, tt.hide)
			}
			startSubtitleMigration(&cfg, root, root, root, mount != nil, stop, log)

			if !tt.pause {
				waitUntil(t, "the default startup migration to complete", complete.Load)
				if migrationRequests.Load() == 0 {
					t.Fatal("the default startup migration made no Plex requests")
				}
				return
			}
			if !paused.Load() {
				t.Fatal("startup did not report that the migration was paused")
			}

			stub := filepath.Join(root, "movie.mkv")
			// A legacy stub without a torrent ID still triggers the section refresh.
			if err := os.WriteFile(stub, []byte("http://127.0.0.1:8090/legacy"), 0600); err != nil {
				t.Fatal(err)
			}
			manager := library.New(library.Config{
				MoviesDir: root, MovieSection: cfg.Plex.LibraryID, RefreshDelay: time.Millisecond, Logger: log,
				MediaServer: mediaserver.New(cfg.Plex.URL, cfg.Plex.Token),
			})
			if _, err := manager.Remove(t.Context(), library.RemoveRequest{Path: stub}); err != nil {
				t.Fatalf("remove movie: %v", err)
			}
			waitUntil(t, "a regular Plex refresh after removal", func() bool { return refreshRequests.Load() > 0 })
			if got := migrationRequests.Load(); got != 0 {
				t.Errorf("paused migration made %d Plex requests", got)
			}
			if after, err := os.ReadFile(journal); err != nil || string(after) != string(before) {
				t.Errorf("paused migration changed the journal: %s (%v)", after, err)
			}
			if _, err := os.Stat(journal + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("paused migration should not open a journal lock file: %v", err)
			}
		})
	}
}

func TestSubtitleMigrationRecognizesOnlyProvenMountPaths(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "stubs")
	mount := filepath.Join(root, "mount")
	library := filepath.Join(root, "library")
	for _, dir := range []string{filepath.Join(source, "movies"), library, mount} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeStub(t, filepath.Join(source, "movies", "stub.mkv"), strings.Repeat("a", 40), 30<<20)
	writeStub(t, filepath.Join(source, "movies", "wrong.mkv"), strings.Repeat("b", 40), 30<<20)
	if err := os.WriteFile(filepath.Join(source, "movies", "invalid.mkv"), []byte("not a stub"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"renamed.mkv":         "/remote-mount/movies/stub.mkv",
		"relative.mkv":        "../remote-mount/movies/stub.mkv",
		"false-basename.mkv":  "/other-mount/movies/stub.mkv",
		"local-mount.mkv":     filepath.Join(mount, "movies", "stub.mkv"),
		"wrong-directory.mkv": "/remote-mount/tv/wrong.mkv",
	} {
		if err := os.Symlink(target, filepath.Join(library, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(library, "stub.mkv"), []byte("ordinary movie"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("movies", filepath.Join(source, "alias")); err != nil {
		t.Fatal(err)
	}
	match, err := newSubtitlePartMatcher(source, mount, map[string]string{
		"/movies": library, "/remote-mount": mount,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer match.close()
	for path, want := range map[string]bool{
		filepath.Join(mount, "movies", "stub.mkv"): true,
		"/remote-mount/movies/stub.mkv":            true,
		"/movies/renamed.mkv":                      true,
		"/movies/relative.mkv":                     true,
		"/movies/local-mount.mkv":                  true,
		"/movies/false-basename.mkv":               false,
		"/movies/wrong-directory.mkv":              false,
		"/movies/stub.mkv":                         false,
		"/movies/missing-library-file.mkv":         false,
		"/remote-mount/movies/invalid.mkv":         false,
		"/remote-mount/movies/missing.mkv":         false,
		"/remote-mount/alias/stub.mkv":             false,
		"/remote-mount/outside/../movies/stub.mkv": false,
		"/remote-mounting/movies/stub.mkv":         false,
		"/other-mount/movies/stub.mkv":             false,
		"stub.mkv":                                 false,
	} {
		if got := (match.partIdentity(path) != ""); got != want {
			t.Errorf("match(%q) = %t, want %t", path, got, want)
		}
	}
}

func TestSubtitleMigrationResumesAndReversesOnlyVerifiedLeaves(t *testing.T) {
	root := t.TempDir()
	source, mount := filepath.Join(root, "stubs"), filepath.Join(root, "mount")
	for _, dir := range []string{source, mount} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeStub(t, filepath.Join(source, "stub.mkv"), strings.Repeat("a", 40), 30<<20)
	replacedStub := filepath.Join(source, "replaced.mkv")
	writeStub(t, replacedStub, strings.Repeat("b", 40), 30<<20)
	var mu sync.Mutex
	var puts []int
	putKeys := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), puts...)
	}
	var requests atomic.Int32
	var restoring atomic.Bool
	stopAfterFirst := false
	var cancel context.CancelFunc
	known := fmt.Sprintf(`<Media><Part file="%s"><Stream streamType="1"/><Stream streamType="3" index="2"/></Part></Media>`, filepath.Join(mount, "stub.mkv"))
	external := strings.ReplaceAll(known, ` index="2"`, ` key="/library/streams/77"`)
	unknown := `<Media><Part file="/unrelated/stub.mkv" /></Media>`
	leaf := func(id int, kind, media string) string {
		return fmt.Sprintf(`<Video ratingKey="%d" type="%s">%s</Video>`, id, kind, media)
	}
	items := map[int]string{
		1: leaf(1, "movie", known), 2: leaf(2, "movie", known+unknown),
		3: leaf(3, "episode", known), 4: leaf(4, "show", known),
		5: leaf(5, "movie", unknown), 6: leaf(6, "movie", external),
		7: leaf(7, "movie", strings.ReplaceAll(external, "stub.mkv", "replaced.mkv")),
		8: leaf(8, "movie", external),
		9: leaf(9, "movie", strings.ReplaceAll(known, `<Media>`, `<Media container="mp4">`)),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/identity":
			_, _ = io.WriteString(w, `<MediaContainer machineIdentifier="fixture-server"/>`)
		case "/activities":
			_, _ = io.WriteString(w, `<MediaContainer size="0"/>`)
		case "/library/sections/1/all", "/library/sections/2/all":
			movie := r.URL.Path == "/library/sections/1/all"
			order, kind := []int{1, 2, 5, 6, 7, 9}, "1"
			if restoring.Load() {
				order = append([]int{8}, order...)
			}
			if !movie {
				order, kind = []int{3, 4}, "4"
			}
			if r.URL.Query().Get("type") != kind {
				t.Error("requested wrong Plex item type")
			}
			offset, _ := strconv.Atoi(r.URL.Query().Get("X-Plex-Container-Start"))
			_, _ = fmt.Fprintf(w, `<MediaContainer offset="%d" size="1" totalSize="%d">%s</MediaContainer>`, offset, len(order), items[order[offset]])
		default:
			parts := strings.Split(r.URL.Path, "/")
			id, _ := strconv.Atoi(parts[3])
			if r.Method == http.MethodPut && len(parts) == 5 && parts[4] == "analyze" {
				mu.Lock()
				puts = append(puts, id)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			section := 1
			if id == 3 || id == 4 {
				section = 2
			}
			current := items[id]
			analyzed := 0
			for _, key := range putKeys() {
				if id == key {
					analyzed++
				}
			}
			if analyzed == 1 {
				current = strings.ReplaceAll(current, `<Stream streamType="3" index="2"/>`, "")
			}
			_, _ = fmt.Fprintf(w, `<MediaContainer size="1" librarySectionID="%d">%s</MediaContainer>`, section, current)
		}
	}))
	defer srv.Close()
	cfg := &config.Config{}
	cfg.Plex.URL, cfg.Plex.Token = srv.URL, "fixture-token"
	cfg.Plex.LibraryID, cfg.Plex.TVLibraryID = 1, 2
	migration := newSubtitleMigration(cfg, root, source, mount, false, slog.New(slog.DiscardHandler))
	migration.wait = func(ctx context.Context, _ time.Duration) bool {
		if stopAfterFirst && len(putKeys()) == 1 {
			cancel()
		}
		return ctx.Err() == nil
	}
	if err := migration.run(context.Background()); err != nil || requests.Load() != 0 {
		t.Fatalf("first disabled boot: requests=%d error=%v", requests.Load(), err)
	}
	migration.hide = true
	ctx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	cancel = cancelRun
	stopAfterFirst = true
	_ = migration.run(ctx)
	if got := putKeys(); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("stopped after requests %+v, want [1]", got)
	}
	stopAfterFirst = false
	if err := migration.run(context.Background()); err != nil || !reflect.DeepEqual(putKeys(), []int{1, 3}) {
		t.Fatalf("resume: requests=%+v error=%v", putKeys(), err)
	}
	n := requests.Load()
	if err := migration.run(context.Background()); err != nil || n+1 != requests.Load() || !reflect.DeepEqual(putKeys(), []int{1, 3}) {
		t.Fatalf("restarted after completion: requests=%d (was %d) error=%v", requests.Load(), n, err)
	}
	migration.hide = false
	writeStub(t, replacedStub, strings.Repeat("c", 40), 30<<20)
	restoring.Store(true)
	if err := migration.run(context.Background()); err != nil || !reflect.DeepEqual(putKeys(), []int{1, 3, 1, 3, 8, 6, 7}) {
		t.Fatalf("restore: requests=%+v error=%v", putKeys(), err)
	}
	j, err := loadSubtitleJournal(migration.path)
	if err != nil || subtitleTestState(j, 1) != subtitleVerified || subtitleTestState(j, 3) != subtitleVerified || subtitleTestState(j, 6) != subtitleFallback {
		t.Fatalf("restore journal = %+v, error=%v", j, err)
	}
}

func TestSubtitleMigrationPausesBeforeAnalyzeAndWaitsForVerifiedRemoval(t *testing.T) {
	root := t.TempDir()
	mount := filepath.Join(root, "mount")
	writeStub(t, filepath.Join(root, "stub.mkv"), strings.Repeat("a", 40), 30<<20)
	var puts, polls, activities atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedded := `<Stream streamType="3" index="2"/>`
		if puts.Load() != 0 && polls.Add(1) >= 3 {
			embedded = ""
		}
		leaf := fmt.Sprintf(`<Video ratingKey="1" type="movie"><Media><Part file="%s"><Stream streamType="1"/>%s</Part></Media></Video>`, filepath.Join(mount, "stub.mkv"), embedded)
		switch r.Method + " " + r.URL.Path {
		case "GET /identity":
			_, _ = io.WriteString(w, `<MediaContainer machineIdentifier="fixture-server"/>`)
		case "GET /activities":
			busy := 0
			if activities.Add(1) == 1 {
				busy = 1
			}
			_, _ = fmt.Fprintf(w, `<MediaContainer size="%d"/>`, busy)
		case "GET /library/sections/1/all", "GET /library/metadata/1":
			_, _ = fmt.Fprintf(w, `<MediaContainer size="1" librarySectionID="1">%s</MediaContainer>`, leaf)
		case "PUT /library/metadata/1/analyze":
			if activities.Load() != 3 {
				t.Error("analyzed while Plex was busy")
			}
			puts.Add(1)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	cfg := &config.Config{}
	cfg.Plex.URL, cfg.Plex.Token, cfg.Plex.LibraryID = srv.URL, "fixture-token", 1
	migration := newSubtitleMigration(cfg, root, root, mount, true, slog.New(slog.DiscardHandler))
	playChecks := 0
	migration.isPlaying = func() bool {
		playChecks++
		return playChecks <= 2
	}
	var waits []time.Duration
	migration.wait = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	if err := migration.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if puts.Load() != 1 || polls.Load() != 3 || playChecks != 8 {
		t.Fatalf("PUTs=%d detail polls=%d playback checks=%d", puts.Load(), polls.Load(), playChecks)
	}
	wantWaits := []time.Duration{subtitleItemInterval, subtitlePollInterval, subtitlePollInterval, subtitlePollInterval, subtitlePollInterval, subtitlePollInterval, subtitlePollInterval}
	if !reflect.DeepEqual(waits, wantWaits) {
		t.Fatalf("waits = %v, want %v", waits, wantWaits)
	}
	j, err := loadSubtitleJournal(migration.path)
	if err != nil || !j.complete || subtitleTestState(j, 1) != subtitleVerified {
		t.Fatalf("persisted journal = %+v, err=%v", j, err)
	}
}

func TestSubtitleJournalRecoversTornAppendAndFailsClosedOnCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subtitle.jsonl")
	initial := "{\"version\":1,\"hide\":true,\"scope\":\"\",\"server\":\"\"}\n" +
		"{\"key\":11,\"state\":\"verified\"}\n{\"key\":12,\"state\":\"intent\"}\n{\"key\":12,\"state\":\"submitted\"}\n"
	if err := os.WriteFile(path, []byte(initial+`{"key":12,"st`), 0600); err != nil {
		t.Fatal(err)
	}
	journal, err := loadSubtitleJournal(path)
	if err != nil || journal.pending != 12 || !journal.pendingAccepted || subtitleTestState(journal, 11) != subtitleVerified {
		t.Fatalf("load = %+v, err=%v", journal, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != initial {
		t.Fatalf("repaired journal = %q, err=%v", data, err)
	}
	if err := journal.record(12, subtitleVerified); err != nil {
		t.Fatal(err)
	}
	if err := journal.record(0, subtitleComplete); err != nil {
		t.Fatal(err)
	}
	if journal, err = loadSubtitleJournal(path); err != nil || !journal.complete || subtitleTestState(journal, 12) != subtitleVerified {
		t.Fatalf("reloaded = %+v, err=%v", journal, err)
	}
	if err := os.WriteFile(path, []byte(initial+"bad\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSubtitleJournal(path); err == nil {
		t.Fatal("load accepted complete but corrupt record")
	}
}

func TestSubtitleMigrationDoesNotRepeatAnAmbiguousRestore(t *testing.T) {
	var puts atomic.Int32
	migration := singleSubtitleMigration(t, func(w http.ResponseWriter) {
		puts.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close() // Plex accepted work before the proxy lost the response.
	}, nil, "") // original stream details were unproven during the enabling pass
	if err := migration.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	migration.hide = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	migration.wait = func(ctx context.Context, d time.Duration) bool {
		if d == subtitleRestoreWait {
			cancel()
		}
		return ctx.Err() == nil
	}
	_ = migration.run(ctx)
	j, err := loadSubtitleJournal(migration.path)
	if err != nil || j.pending != 1 || puts.Load() != 1 {
		t.Fatalf("outstanding journal = %+v, PUTs=%d, error=%v", j, puts.Load(), err)
	}
	migration.wait = func(context.Context, time.Duration) bool { return true }
	if err := migration.run(context.Background()); err != nil || puts.Load() != 1 {
		t.Fatalf("resuming ambiguous attempt: PUTs=%d, error=%v", puts.Load(), err)
	}
	migration.scope = "new-mapping"
	if err := migration.run(context.Background()); err != nil || puts.Load() != 1 {
		t.Fatalf("scope change retried an ambiguous attempt: PUTs=%d, error=%v", puts.Load(), err)
	}
}

func TestSubtitleMigrationCannotAnalyzeWithoutDurableIntent(t *testing.T) {
	var puts atomic.Int32
	var path string
	migration := singleSubtitleMigration(t, func(w http.ResponseWriter) {
		puts.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}, func() {
		if err := os.Rename(path, path+".backup"); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Error(err)
		}
	}, `<Stream streamType="1"/><Stream streamType="3" index="2"/>`)
	path = migration.path
	if err := migration.run(context.Background()); err == nil || puts.Load() != 0 {
		t.Fatalf("after journal write failure: PUTs=%d, error=%v", puts.Load(), err)
	}
}

func singleSubtitleMigration(t *testing.T, analyze func(http.ResponseWriter), beforeDetail func(), streams string) *subtitleMigration {
	t.Helper()
	return singleSubtitleMigrationWithStreams(t, analyze, beforeDetail, func() string { return streams })
}

func singleSubtitleMigrationWithStreams(t *testing.T, analyze func(http.ResponseWriter), beforeDetail func(), streams func() string) *subtitleMigration {
	t.Helper()
	root := t.TempDir()
	mount := filepath.Join(root, "mount")
	writeStub(t, filepath.Join(root, "stub.mkv"), strings.Repeat("a", 40), 30<<20)
	leaf := func() string {
		return fmt.Sprintf(`<MediaContainer size="1" librarySectionID="1"><Video ratingKey="1" type="movie"><Media><Part file="%s">%s</Part></Media></Video></MediaContainer>`, filepath.Join(mount, "stub.mkv"), streams())
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /identity":
			_, _ = io.WriteString(w, `<MediaContainer machineIdentifier="fixture-server"/>`)
		case "GET /activities":
			_, _ = io.WriteString(w, `<MediaContainer size="0"/>`)
		case "GET /library/sections/1/all":
			_, _ = io.WriteString(w, leaf())
		case "GET /library/metadata/1":
			if beforeDetail != nil {
				beforeDetail()
			}
			_, _ = io.WriteString(w, leaf())
		case "PUT /library/metadata/1/analyze":
			analyze(w)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{}
	cfg.Plex.URL, cfg.Plex.Token, cfg.Plex.LibraryID = srv.URL, "fixture-token", 1
	migration := newSubtitleMigration(cfg, root, root, mount, true, slog.New(slog.DiscardHandler))
	migration.wait = func(context.Context, time.Duration) bool { return true }
	return migration
}

func TestSubtitleMigrationRollbackRequiresOriginalEmbeddedTrackCount(t *testing.T) {
	const original = 4
	for _, tc := range []struct {
		name          string
		beforeRestore int32
		restart       bool
		wantPuts      int32
		wantOutcome   string
	}{
		{"partial stays unconfirmed", 0, false, 2, subtitleUnconfirmed},
		{"full restoration after restart", 0, true, 2, subtitleVerified},
		{"all tracks already present", original, false, 1, subtitleVerified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var puts, embedded atomic.Int32
			embedded.Store(original)
			m := singleSubtitleMigrationWithStreams(t, func(w http.ResponseWriter) {
				if puts.Add(1) == 1 {
					embedded.Store(0) // enabling reanalysis clears the saved streams
				} else {
					embedded.Store(1) // the rollback's current result is partial
				}
				w.WriteHeader(http.StatusAccepted)
			}, nil, func() string {
				return `<Stream streamType="1"/>` + strings.Repeat(`<Stream streamType="3"/>`, int(embedded.Load()))
			})
			if err := m.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			m.hide = false
			embedded.Store(tc.beforeRestore)
			if tc.restart {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				m.wait = func(ctx context.Context, d time.Duration) bool {
					if d == subtitlePollInterval && puts.Load() == 2 {
						cancel() // after one partial verification response
					}
					return ctx.Err() == nil
				}
				if err := m.run(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("after one partial result: error=%v, want cancellation", err)
				}
				j, err := loadSubtitleJournal(m.path)
				if err != nil || j.pending != 1 || !j.pendingAccepted {
					t.Fatalf("partial restoration journal = %+v, error=%v", j, err)
				}
				embedded.Store(original)
				m.wait = func(context.Context, time.Duration) bool { return true }
			}
			if err := m.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			j, err := loadSubtitleJournal(m.path)
			if err != nil || subtitleTestState(j, 1) != tc.wantOutcome || puts.Load() != tc.wantPuts {
				t.Fatalf("rollback: journal=%+v PUTs=%d err=%v, want %s and %d PUTs", j, puts.Load(), err, tc.wantOutcome, tc.wantPuts)
			}
		})
	}
}

func TestSubtitleMigrationRecordsMissingStreamDetails(t *testing.T) {
	var puts, reads atomic.Int32
	m := singleSubtitleMigration(t, func(w http.ResponseWriter) {
		puts.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}, func() { reads.Add(1) }, "")
	if err := m.run(context.Background()); err != nil || puts.Load() != 0 || reads.Load() != 3 {
		t.Fatalf("without stream details: reads=%d PUTs=%d err=%v", reads.Load(), puts.Load(), err)
	}
	j, err := loadSubtitleJournal(m.path)
	if err != nil || subtitleTestState(j, 1) != subtitleNoStreams {
		t.Fatalf("missing stream details journal = %+v err=%v", j, err)
	}
}

func TestSubtitleJournalRetainsBackoffAndBaselineAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subtitle.jsonl")
	j := &subtitleJournal{path: path, header: subtitleJournalHeader{Version: 1}, done: make(map[subtitleMediaKey]subtitleEvidence)}
	if err := j.rewrite(); err != nil {
		t.Fatal(err)
	}
	for key := int64(1); key <= subtitleBackoffAfter; key++ {
		if err := j.append(subtitleJournalEvent{Key: key, subtitleEvidence: subtitleEvidence{State: subtitleIntent, Baseline: 2}}); err != nil {
			t.Fatal(err)
		}
		loaded, err := loadSubtitleJournal(path)
		if err != nil || loaded.pendingEvidence.Baseline != 2 || loaded.pending != key {
			t.Fatalf("loaded intent = %+v, error=%v", loaded, err)
		}
		j = loaded
		if err := j.record(key, subtitleAmbiguous); err != nil {
			t.Fatal(err)
		}
	}
	j, err := loadSubtitleJournal(path)
	if err != nil || j.header.BackoffUntil <= time.Now().Unix() {
		t.Fatalf("loaded backoff = %+v, error=%v", j, err)
	}
	if err := j.rewrite(); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadSubtitleJournal(path)
	if err != nil || loaded.header.BackoffUntil != j.header.BackoffUntil || loaded.header.Unconfirmed != 0 {
		t.Fatalf("compacted backoff = %+v, error=%v", loaded, err)
	}
}

func TestSubtitleMigrationRetriesDefinitivePlexRejections(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var puts atomic.Int32
			m := singleSubtitleMigration(t, func(w http.ResponseWriter) {
				if puts.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}, nil, `<Stream streamType="1"/><Stream streamType="3" index="2"/>`)
			if err := m.run(context.Background()); err == nil || puts.Load() != 1 {
				t.Fatalf("initial rejection: PUTs=%d, error=%v", puts.Load(), err)
			}
			if err := m.run(context.Background()); err != nil || puts.Load() != 2 {
				t.Fatalf("recovery from rejection: PUTs=%d, error=%v", puts.Load(), err)
			}
		})
	}
}

func TestSubtitleMigrationRechecksPlaybackAfterMetadata(t *testing.T) {
	var puts, reads atomic.Int32
	var playing atomic.Bool
	m := singleSubtitleMigration(t, func(w http.ResponseWriter) {
		puts.Add(1)
		if playing.Load() {
			t.Error("analyzed during playback which started during metadata lookup")
		}
		w.WriteHeader(http.StatusAccepted)
	}, func() {
		if reads.Add(1) == 1 {
			playing.Store(true)
		}
	}, `<Stream streamType="1"/><Stream streamType="3" index="2"/>`)
	m.isPlaying = playing.Load
	m.wait = func(context.Context, time.Duration) bool {
		playing.Store(false)
		return true
	}
	if err := m.run(context.Background()); err != nil || puts.Load() != 1 {
		t.Fatalf("late playback: PUTs=%d, error=%v", puts.Load(), err)
	}
}

func TestSubtitleMigrationReadsPinnedSourceRootAndRejectsSpecialFiles(t *testing.T) {
	root := t.TempDir()
	source, mount := filepath.Join(root, "stubs"), filepath.Join(root, "mount")
	writeStub(t, filepath.Join(source, "movie.mkv"), strings.Repeat("a", 40), 30<<20)
	if err := syscall.Mkfifo(filepath.Join(source, "fifo.mkv"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := newSubtitlePartMatcher(source, mount, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	if err := os.Rename(source, source+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if m.partIdentity(filepath.Join(mount, "fifo.mkv")) != "" {
		t.Fatal("FIFO was accepted as a stub")
	}
	if m.partIdentity(filepath.Join(mount, "movie.mkv")) == "" {
		t.Fatal("reading the stub escaped the opened source directory")
	}
}

func TestSubtitleMigrationScopeChangeRetriesDefinitiveFailure(t *testing.T) {
	var puts atomic.Int32
	m := singleSubtitleMigration(t, func(w http.ResponseWriter) {
		if puts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
	}, nil, `<Stream streamType="1"/><Stream streamType="3" index="2"/>`)
	if err := m.run(context.Background()); err != nil || puts.Load() != 1 {
		t.Fatalf("first pass: PUTs=%d, error=%v", puts.Load(), err)
	}
	if err := m.run(context.Background()); err != nil || puts.Load() != 1 {
		t.Fatalf("unchanged scope: PUTs=%d, error=%v", puts.Load(), err)
	}
	m.scope = "new-mapping"
	if err := m.run(context.Background()); err != nil || puts.Load() != 2 {
		t.Fatalf("changed scope: PUTs=%d, error=%v", puts.Load(), err)
	}
}

func subtitleTestState(j *subtitleJournal, key int64) string {
	for identity, e := range j.done {
		if identity.key == key {
			return e.State
		}
	}
	return ""
}
