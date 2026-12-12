package library

import (
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/metadb"
)

func libraryRequest(t *testing.T, handler http.HandlerFunc, method, route, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(method, route, strings.NewReader(body)))
	if rec.Code != status {
		t.Fatalf("%s %s = %d, want %d: %s", method, route, rec.Code, status, rec.Body.String())
	}
	return rec
}

func TestStubWalkContinuesAfterAChildDisappears(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name+".mkv"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var visited []string
	err := walkStubPaths(dir, func(path string, _ fs.FileInfo) error {
		name := filepath.Base(path)
		visited = append(visited, name)
		if name == "a.mkv" {
			return os.Remove(filepath.Join(dir, "b.mkv"))
		}
		return nil
	})
	if err != nil || !reflect.DeepEqual(visited, []string{"a.mkv", "c.mkv"}) {
		t.Fatalf("walk visited %v, err = %v, want a.mkv and c.mkv", visited, err)
	}
	err = walkStubPaths(dir, func(string, fs.FileInfo) error { return fs.ErrPermission })
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("incomplete walk lost its error: %v", err)
	}
}

func TestUnsafeStubKeepsColdPolicyAndTorrent(t *testing.T) {
	tests := map[string]func(path string) error{
		"fifo": func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"symlink": func(path string) error {
			target := filepath.Join(t.TempDir(), "target.mkv")
			if err := WriteStub(target, "http://engine/stream?link="+charOtherHash+"&index=1&play", 10, charOtherHash, ""); err != nil {
				return err
			}
			return os.Symlink(target, path)
		},
		"oversize": func(path string) error {
			return os.WriteFile(path, []byte(strings.Repeat("x\n", 64<<10)), 0o600)
		},
	}
	for name, createBadStub := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			db, err := metadb.New(filepath.Join(root, "state.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			p, err := LoadWarmPolicies(db, nil)
			if err != nil {
				t.Fatal(err)
			}
			eng := &replaceEngine{files: []FileStat{{ID: 1, Path: "Film.mkv", Length: 1 << 30}}}
			m := New(Config{MoviesDir: filepath.Join(root, "movies"),
				GoStorm: eng, GoStormURL: "http://engine", WarmPolicies: p})
			if _, err := m.Add(t.Context(), AddRequest{Title: "Film", Hash: charPackHash, WarmPolicy: WarmCold}); err != nil {
				t.Fatal(err)
			}
			bad := filepath.Join(m.cfg.MoviesDir, "bad.mkv")
			if err := createBadStub(bad); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				_, err := readStub(bad)
				result <- err
			}()
			select {
			case err := <-result:
				if err == nil {
					t.Fatalf("read unsafe %s as a stub", name)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("reading unsafe %s blocked", name)
			}
			if _, err := m.Remove(t.Context(), RemoveRequest{Hash: charPackHash}); err != nil {
				t.Fatal(err)
			}
			if !p.Cold(charPackHash) || p.ColdFiles() != 0 || len(eng.removed) != 0 {
				t.Fatalf("incomplete inventory cleared the cold override or engine record: %v", eng.removed)
			}
		})
	}
}

func TestLastRemovalReportsPolicyCleanupFailureAndSupportsRetry(t *testing.T) {
	root := t.TempDir()
	db, err := metadb.New(filepath.Join(root, "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	p, err := LoadWarmPolicies(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := &replaceEngine{files: []FileStat{{ID: 1, Path: "Film.mkv", Length: 1 << 30}}}
	h := NewHandler(New(Config{MoviesDir: filepath.Join(root, "movies"),
		GoStorm: eng, GoStormURL: "http://engine", WarmPolicies: p}))
	libraryRequest(t, h.Add, http.MethodPost, "/api/library/add",
		fmt.Sprintf(`{"title":"Film","hash":%q,"warm_policy":"cold"}`, charPackHash), http.StatusCreated)
	_, err = db.SQL().Exec(`
		CREATE TRIGGER fail_cold_delete BEFORE DELETE ON cold_releases
		BEGIN SELECT RAISE(FAIL, 'injected delete failure'); END;
	`)
	if err != nil {
		t.Fatal(err)
	}
	rec := libraryRequest(t, h.Remove, http.MethodPost, "/api/library/remove",
		fmt.Sprintf(`{"hash":%q}`, charPackHash), http.StatusOK)
	var removed RemoveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &removed); err != nil || len(removed.Removed) != 1 || len(removed.Warnings) != 1 ||
		!strings.Contains(removed.Warnings[0], "/api/library/policy") || strings.Contains(rec.Body.String(), "injected delete failure") {
		t.Fatalf("removal response = %s, err = %v", rec.Body.String(), err)
	}
	if !p.Cold(charPackHash) || p.ColdFiles() != 0 || !reflect.DeepEqual(eng.removed, []string{charPackHash}) {
		t.Fatalf("cleanup failure should retain only the policy, removed torrents: %v", eng.removed)
	}

	set := func(hash, value string, status int) {
		t.Helper()
		libraryRequest(t, h.Policy, http.MethodPost, "/api/library/policy",
			fmt.Sprintf(`{"hash":%q,"warm_policy":%q}`, hash, value), status)
	}
	set(charPackHash, "normal", http.StatusServiceUnavailable)
	set(charPackHash, "cold", http.StatusNotFound)
	set(charOtherHash, "normal", http.StatusNotFound)
	if _, err := db.SQL().Exec("DROP TRIGGER fail_cold_delete"); err != nil {
		t.Fatal(err)
	}
	set(charPackHash, "normal", http.StatusOK)
	if hashes, err := db.ColdReleases(); err != nil || len(hashes) != 0 || p.Cold(charPackHash) {
		t.Fatalf("successful retry left the override: %v, err = %v", hashes, err)
	}
	set(charPackHash, "normal", http.StatusNotFound)
}

func TestColdAbsolutePackSQLiteRoundTrip(t *testing.T) {
	const n = 5228
	root := t.TempDir()
	path := filepath.Join(root, "state.db")
	eng := &replaceEngine{files: make([]FileStat, 0, n+2)}
	for ep := 1; ep <= n; ep++ {
		eng.files = append(eng.files, FileStat{ID: ep, Path: fmt.Sprintf("Series/Series.EP%d.mkv", ep), Length: 1 << 30})
	}
	eng.files = append(eng.files,
		FileStat{ID: n + 1, Path: "Series/Series.EP5228.srt", Length: 128},
		FileStat{ID: n + 2, Path: "Series/Sample/Series.EP5229.mkv", Length: 16 << 20},
	)
	var db *metadb.DB
	var p *WarmPolicies
	var h *Handler
	var changes []string
	var added []int
	reopen := func() {
		t.Helper()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		db, err = metadb.New(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		p, err = LoadWarmPolicies(db, func(hash string, cold bool) {
			if p.Cold(hash) != cold {
				t.Error("policy callback ran before publishing its new value")
			}
			changes = append(changes, fmt.Sprintf("%s:%t", hash, cold))
		})
		if err != nil {
			t.Fatal(err)
		}
		m := New(Config{
			MoviesDir: filepath.Join(root, "movies"), TVDir: filepath.Join(root, "tv"),
			GoStorm: eng, GoStormURL: "http://engine", Registry: db, WarmPolicies: p,
			Logger: slog.New(slog.DiscardHandler), TokenSet: func() bool { return true },
			Confirm: func(string, int) {},
			FileState: func(string, int) FileFacts {
				return FileFacts{Queued: true}
			},
			OnAdded: func(hash string, files []AddedFile) {
				if !p.Cold(hash) {
					t.Error("cold add announced stubs without its policy")
				}
				added = append(added, len(files))
			},
		})
		if err := m.InitializeWarmPolicies(); err != nil {
			t.Fatal(err)
		}
		h = NewHandler(m)
	}
	reopen()
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	add := func(hash, policy string, status int) AddResponse {
		t.Helper()
		body := fmt.Sprintf(`{"type":"tv","hash":%q,"title":"Series","season":1,"episode_numbering":"absolute","replace":"never"`, hash)
		if policy != "" {
			body += fmt.Sprintf(`,"warm_policy":%q`, policy)
		}
		rec := libraryRequest(t, h.Add, http.MethodPost, "/api/library/add", body+"}", status)
		var response AddResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		t.Logf("HTTP %d add response: %d bytes", status, rec.Body.Len())
		return response
	}
	checkCount := func(want int64) {
		t.Helper()
		if got := p.ColdFiles(); got != want {
			t.Fatalf("ColdFiles() = %d, want %d", got, want)
		}
	}
	row := func(ep int) *metadb.EpisodeEntry {
		t.Helper()
		got, ok, err := db.GetEpisode(EpisodeKey("Series", 1, ep))
		if err != nil || !ok {
			t.Fatalf("episode %d: row = %+v, exists = %v, err = %v", ep, got, ok, err)
		}
		return got
	}
	stat := func(path string) time.Time {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	assertPolicy := func(rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		var fields PolicyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil || fields.WarmPolicy != want || fields.Hash != charPackHash {
			t.Fatalf("policy = %+v, err = %v, want %q for %s", fields, err, want, charPackHash)
		}
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	begin := time.Now()
	initial := add(charPackHash, "cold", http.StatusCreated)
	runtime.ReadMemStats(&after)
	t.Logf("synthetic pack add: %d episodes in %s, %d bytes allocated", n, time.Since(begin), after.TotalAlloc-before.TotalAlloc)
	if len(initial.Files) != n || initial.Files[n-1].Episode != n || initial.WarmPolicy != "cold" {
		t.Fatal("cold add did not file or report every episode")
	}
	checkCount(n)
	first, middle, last := initial.Files[0].Path, initial.Files[1].Path, initial.Files[n-1].Path
	beforeTime, beforeRow := stat(first), *row(1)
	middleRow := *row(2)
	lastTime := stat(last)
	reopen()
	checkCount(n)
	base32Hash := base32.StdEncoding.EncodeToString(mustHex(t, charPackHash))
	begin = time.Now()
	retry := add(base32Hash, "", http.StatusOK)
	t.Logf("synthetic pack retry: %s", time.Since(begin))
	if !retry.AlreadyPresent || !reflect.DeepEqual(retry.Files, initial.Files) || retry.WarmPolicy != "cold" ||
		stat(first) != beforeTime || *row(1) != beforeRow {
		t.Fatal("identical retry did not preserve the filed release")
	}
	if err := os.Remove(middle); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteEpisode(EpisodeKey("Series", 1, n)); err != nil {
		t.Fatal(err)
	}
	repaired := add(charPackHash, "", http.StatusCreated)
	if !reflect.DeepEqual(repaired.Files, initial.Files) || stat(last) != lastTime ||
		*row(2) != middleRow || row(n).FilePath != last || !exists(middle) || stat(first) != beforeTime || *row(1) != beforeRow {
		t.Fatal("retry did not repair just the missing row and stub")
	}
	checkCount(n)
	if !reflect.DeepEqual(added, []int{n, 1}) || len(changes) != 1 {
		t.Fatalf("callbacks: files %v, policy %v", added, changes)
	}
	add(base32Hash, "normal", http.StatusConflict)
	const policyPath = "/api/library/policy"
	set := func(hash, policy string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return libraryRequest(t, h.Policy, http.MethodPost, policyPath, fmt.Sprintf(`{"hash":%q,"warm_policy":%q}`, hash, policy), status)
	}
	set("broken", "cold", http.StatusBadRequest)
	set(charPackHash, "", http.StatusBadRequest)
	set(charOtherHash, "cold", http.StatusNotFound)
	libraryRequest(t, h.Policy, http.MethodGet, policyPath, "", http.StatusMethodNotAllowed)
	unavailable := NewHandler(New(Config{}))
	libraryRequest(t, unavailable.Policy, http.MethodPost, policyPath,
		fmt.Sprintf(`{"hash":%q,"warm_policy":"cold"}`, charPackHash), http.StatusServiceUnavailable)
	assertPolicy(set(base32Hash, "normal", http.StatusOK), "normal")
	checkCount(0)
	assertPolicy(set(charPackHash, "normal", http.StatusOK), "normal")
	assertPolicy(set(charPackHash, "cold", http.StatusOK), "cold")
	checkCount(n)
	if len(changes) != 3 {
		t.Fatalf("policy changes = %v, want only three transitions", changes)
	}

	file := libraryRequest(t, h.File, http.MethodGet,
		fmt.Sprintf("/api/library/file?hash=%s&file_index=%d", base32Hash, n), "", http.StatusOK)
	assertPolicy(file, "cold")
	var state FileStateResponse
	if err := json.Unmarshal(file.Body.Bytes(), &state); err != nil || state.State != StateAdded || state.Warm.Queued {
		t.Fatalf("cold file reported stale queued work: %+v, err = %v", state, err)
	}
	assertPolicy(libraryRequest(t, h.Confirm, http.MethodPost, "/api/library/confirm",
		fmt.Sprintf(`{"hash":%q,"file_index":%d}`, base32Hash, n), http.StatusOK), "cold")
	list := libraryRequest(t, h.List, http.MethodGet, "/api/library/list?type=tv", "", http.StatusOK)
	t.Logf("HTTP 200 list response: %d bytes", list.Body.Len())
	var items []Item
	if err := json.Unmarshal(list.Body.Bytes(), &items); err != nil || len(items) != n {
		t.Fatalf("list = %d items, err = %v", len(items), err)
	}
	for _, it := range items {
		if it.WarmPolicy != "cold" || it.Episode != it.FileIndex {
			t.Fatalf("listed item lost policy or absolute numbering: %+v", it)
		}
	}
	libraryRequest(t, h.Remove, http.MethodPost, "/api/library/remove", fmt.Sprintf(`{"path":%q}`, first), http.StatusOK)
	checkCount(n - 1)
	if !p.Cold(base32Hash) || len(eng.removed) != 0 {
		t.Fatalf("partial removal lost release policy or engine record: %v", eng.removed)
	}
	libraryRequest(t, h.Remove, http.MethodPost, "/api/library/remove", fmt.Sprintf(`{"hash":%q}`, base32Hash), http.StatusOK)
	checkCount(0)
	set(charPackHash, "cold", http.StatusNotFound)
	reopen()
	if p.Cold(base32Hash) || len(mkvs(t, h.mgr.cfg.TVDir)) != 0 {
		t.Fatal("last removal left a persisted override or a stub")
	}
	rows, err := db.AllEpisodes()
	if err != nil || len(rows) != 0 {
		t.Fatalf("last removal left %d registry rows, err = %v", len(rows), err)
	}
}

func TestColdAddRefusalAndWriteFailureLeaveNoOverride(t *testing.T) {
	root := t.TempDir()
	db, err := metadb.New(filepath.Join(root, "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	p, err := LoadWarmPolicies(db, func(string, bool) { t.Error("an unsuccessful add changed policy") })
	if err != nil {
		t.Fatal(err)
	}
	eng := &replaceEngine{files: []FileStat{
		{ID: 1, Path: "Series.EP1.mkv", Length: 1 << 30},
		{ID: 2, Path: "Series.EP2.mkv", Length: 1 << 30},
	}}
	m := New(Config{TVDir: filepath.Join(root, "tv"), MoviesDir: filepath.Join(root, "movies"),
		GoStorm: eng, GoStormURL: "http://engine", Registry: db, WarmPolicies: p,
		OnAdded: func(string, []AddedFile) { t.Error("an unsuccessful add announced files") },
	})
	h := NewHandler(m)
	req := func(payload string, status int) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"title":"Series","hash":%q,"warm_policy":"cold",%s}`, charPackHash, payload)
		rec := libraryRequest(t, h.Add, http.MethodPost, "/api/library/add", body, status)
		hashes, err := db.ColdReleases()
		if err != nil || p.Cold(charPackHash) || p.ColdFiles() != 0 || len(hashes) != 0 {
			t.Fatalf("unsuccessful add changed policy: %v, %v", hashes, err)
		}
		return rec
	}
	req(`"type":"movie","dry_run":true`, http.StatusOK)
	_, err = db.SQL().Exec(`
		CREATE TRIGGER verify_cold_before_stub
		BEFORE INSERT ON tv_episodes
		WHEN NOT EXISTS (SELECT 1 FROM cold_releases WHERE hash = NEW.hash)
		BEGIN SELECT RAISE(FAIL, 'cold override must exist before registry write'); END;
		CREATE TRIGGER fail_second_episode
		BEFORE INSERT ON tv_episodes
		WHEN NEW.episode_key = 'series_s01e02'
		BEGIN SELECT RAISE(FAIL, 'injected episode registration failure'); END;
	`)
	if err != nil {
		t.Fatal(err)
	}
	failed := req(`"type":"tv","season":1,"episode_numbering":"absolute"`, http.StatusInternalServerError)
	if !strings.Contains(failed.Body.String(), "injected episode registration failure") {
		t.Fatal(failed.Body.String())
	}
	if files := mkvs(t, m.cfg.TVDir); len(files) != 0 {
		t.Fatalf("failed add left stubs: %v", files)
	}
	if rows, err := db.AllEpisodes(); err != nil || len(rows) != 0 {
		t.Fatalf("failed add left rows: %v, %v", rows, err)
	}
}

func TestAbsolutePackUsesOnlyUnambiguousEPFileTokens(t *testing.T) {
	e := newCharEnv(t,
		FileStat{ID: 1, Path: "Series/Series.EP5228.1080p.mkv", Length: 1 << 30},
		FileStat{ID: 2, Path: "Series/Series.EP5228.en.srt", Length: 2048},
		FileStat{ID: 3, Path: "Series/Series.EP5229.EP5230.mkv", Length: 1 << 30},
		FileStat{ID: 4, Path: "Series/Series.S02E5229.mkv", Length: 1 << 30},
		FileStat{ID: 5, Path: "Series/Series.XEP5229.mkv", Length: 1 << 30},
		FileStat{ID: 6, Path: "Series/Series.EP5229X.mkv", Length: 1 << 30},
		FileStat{ID: 7, Path: "Series/EP5229/unnamed.mkv", Length: 1 << 30},
		FileStat{ID: 8, Path: "Series/Sample/Series.EP5229.mkv", Length: 10 << 20},
		FileStat{ID: 9, Path: "Series/Series.EP0.mkv", Length: 1 << 30},
		FileStat{ID: 10, Path: "Series/Series.EP1234567.mkv", Length: 1 << 30},
		FileStat{ID: 11, Path: "Series/Series.EP5229-5230.mkv", Length: 1 << 30},
	)
	h := NewHandler(e.m)
	body := fmt.Sprintf(`{"type":"tv","hash":%q,"title":"Series","season":2,"episode_numbering":"absolute"}`, charPackHash)
	rec := libraryRequest(t, h.Add, http.MethodPost, "/api/library/add", body, http.StatusCreated)
	var add AddResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &add); err != nil {
		t.Fatal(err)
	}
	if len(add.Files) != 1 || add.Files[0].Episode != 5228 || add.Files[0].Season != 2 || add.Files[0].FileIndex != 1 ||
		!strings.HasSuffix(add.Files[0].Path, "/Series/Season.02/Series_S02E5228_11111111.mkv") {
		t.Fatalf("files = %+v, want only Series_S02E5228_11111111.mkv (file 1)", add.Files)
	}
	libraryRequest(t, h.Add, http.MethodPost, "/api/library/add", body, http.StatusOK)
}

func TestAddValidatesNewControlsBeforeContactingEngine(t *testing.T) {
	for name, payload := range map[string]string{
		"unknown_policy":              `"type":"movie","warm_policy":"automatic"`,
		"unknown_numbering":           `"type":"tv","season":1,"episode_numbering":"other"`,
		"movie_absolute":              `"type":"movie","episode_numbering":"absolute"`,
		"episode_absolute":            `"type":"tv","season":1,"episode":1,"episode_numbering":"absolute"`,
		"nonpositive_absolute_season": `"type":"tv","season":0,"episode_numbering":"absolute"`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newCharEnv(t, movieTorrent...)
			h := NewHandler(e.m)
			body := fmt.Sprintf(`{"hash":%q,"title":"Series",%s}`, charPackHash, payload)
			libraryRequest(t, h.Add, http.MethodPost, "/api/library/add", body, http.StatusBadRequest)
			if len(mkvs(t, e.movies)) != 0 || len(mkvs(t, e.tv)) != 0 || len(e.reg.rows) != 0 {
				t.Fatal("invalid request wrote library state")
			}
		})
	}
}
