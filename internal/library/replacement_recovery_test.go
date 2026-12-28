package library

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flodni/internal/metadb"
)

func recoveryManager(t *testing.T, dir string) (*Manager, *metadb.DB) {
	t.Helper()
	db, err := metadb.New(filepath.Join(dir, "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tv := filepath.Join(dir, "tv")
	eng := &replaceEngine{files: []FileStat{{ID: 1, Path: "Show.S01E01.mkv", Length: 100 << 20}, {ID: 2, Path: "Show.S01E02.mkv", Length: 100 << 20}, {ID: 3, Path: "Show.S01E03.mkv", Length: 100 << 20}}}
	m := New(Config{TVDir: tv, MoviesDir: filepath.Join(dir, "movies"), Registry: db, GoStormURL: "http://engine", GoStorm: eng, Replacements: RecoverReplacements(dir, tv, db, nil)})
	return m, db
}

func setupReplacement(t *testing.T, dir string) (*Manager, *metadb.DB, AddRequest) {
	t.Helper()
	m, db := recoveryManager(t, dir)
	req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: sharedIncoming, Replace: ReplaceAlways}
	for i, h := range []string{sharedPrior, oldHash} {
		old := req
		old.Episode, old.Hash = i+1, h
		if _, err := m.Add(t.Context(), old); err != nil {
			t.Fatal(err)
		}
	}
	return m, db, req
}

func interruptAt(t *testing.T, m *Manager, req AddRequest, step string) {
	t.Helper()
	stop := errors.New("simulated crash")
	m.cfg.Replacements.step = func(s string) error {
		if step == s {
			panic(stop)
		}
		return nil
	}
	defer func() {
		if e := recover(); e != stop {
			t.Fatalf("did not stop at %q: %v", step, e)
		}
	}()
	_, err := m.Add(t.Context(), req)
	t.Fatalf("did not reach %q, err=%v", step, err)
}

func verifyReplacement(t *testing.T, m *Manager, db *metadb.DB, committed bool) {
	t.Helper()
	if m.cfg.Replacements.Paused() {
		t.Fatal("unexpected recovery hold")
	}
	if digest, _, err := db.ReplacementMarker(); err != nil || digest != "" || exists(filepath.Join(m.cfg.Replacements.dir, journalName)) {
		t.Fatalf("residual intent %q,%v", digest, err)
	}
	want := []string{sharedPrior, oldHash}
	if committed {
		want = []string{sharedIncoming, sharedIncoming, sharedIncoming}
	}
	entries, err := db.AllEpisodes()
	if err != nil || len(entries) != len(want) || len(mkvs(t, m.cfg.TVDir)) != len(want) {
		t.Fatalf("rows=%+v files=%v error=%v", entries, mkvs(t, m.cfg.TVDir), err)
	}
	for i, h := range want {
		row, ok, err := db.GetEpisode(EpisodeKey("Show", 1, i+1))
		if err != nil || !ok || row.Hash != h || readStubOnly(row.FilePath).Hash != h {
			t.Fatalf("episode %d: %+v,%v", i+1, row, err)
		}
	}
}

func TestReplacementCrashBoundaries(t *testing.T) {
	for _, step := range []string{"prepared", "stub-0", "stub-1", "stub-2", "committed", "cleanup-1"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			interruptAt(t, m, req, step)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				m, db = recoveryManager(t, dir)
				verifyReplacement(t, m, db, step == "committed" || step == "cleanup-1")
				if len(m.cfg.GoStorm.(*replaceEngine).removed) > 0 {
					t.Fatal("recovery dropped a torrent")
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReplacementProcessCrash(t *testing.T) {
	if dir := os.Getenv("FLODNI_TEST_REPLACEMENT_CHILD"); dir != "" {
		m, _, req := setupReplacement(t, dir)
		stop := os.Getenv("FLODNI_TEST_REPLACEMENT_STEP")
		if stop == "stub-0" {
			req.Episode = 1
		}
		m.cfg.Replacements.step = func(step string) error {
			if step == stop {
				os.Exit(72)
			}
			return nil
		}
		_, _ = m.Add(t.Context(), req)
		t.Fatal("no crash")
	}
	for _, step := range []string{"stub-0", "stub-1", "committed", "cleanup-1", "marker-cleared"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestReplacementProcessCrash$")
			cmd.Env = append(os.Environ(), "FLODNI_TEST_REPLACEMENT_CHILD="+dir, "FLODNI_TEST_REPLACEMENT_STEP="+step)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 72 {
				t.Fatalf("child: %v %s", err, out)
			}
			if !exists(filepath.Join(dir, "state.db-wal")) {
				t.Fatal("child did not leave an open WAL")
			}
			m, db := recoveryManager(t, dir)
			if step == "marker-cleared" {
				if !m.cfg.Replacements.Paused() || !exists(filepath.Join(dir, journalName)) {
					t.Fatal("orphaned journal lost")
				}
				return
			}
			verifyReplacement(t, m, db, step == "committed" || step == "cleanup-1")
		})
	}
}

func TestReplacementReviewPreservesWholePack(t *testing.T) {
	for _, kind := range []string{"tamper", "mode", "missing", "symlink", "copied", "oversize", "alias", "moved", "changed", "row", "extra row", "extra normalized row", "disabled", "marker", "season alias", "moved parent", "changed prior", "legacy registry"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			interruptAt(t, m, req, "stub-2")
			journal := filepath.Join(dir, journalName)
			first := filepath.Join(m.cfg.TVDir, "Show", "Season.01", EpisodeFilename("Show", 1, 1, sharedIncoming[:8]))
			last := filepath.Join(filepath.Dir(first), EpisodeFilename("Show", 1, 3, sharedIncoming[:8]))
			before := readFile(t, first)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "tamper":
				must(os.WriteFile(journal, []byte("{}"), 0600))
			case "mode":
				must(os.Chmod(journal, 0644))
			case "missing":
				must(os.Rename(journal, journal+".saved"))
			case "copied":
				must(os.Rename(journal, journal+".saved"))
				must(os.WriteFile(journal, []byte(readFile(t, journal+".saved")), 0600))
			case "season alias", "moved parent":
				season := filepath.Dir(first)
				must(os.Rename(season, season+".saved"))
				if kind == "season alias" {
					must(os.Symlink(filepath.Base(season)+".saved", season))
				} else {
					must(os.Mkdir(season, 0755))
					names, err := os.ReadDir(season + ".saved")
					must(err)
					for _, file := range names {
						must(os.Rename(filepath.Join(season+".saved", file.Name()), filepath.Join(season, file.Name())))
					}
				}
			case "changed prior":
				prior := filepath.Join(filepath.Dir(first), EpisodeFilename("Show", 1, 2, oldHash[:8]))
				must(WriteStub(prior, m.streamURL(newHash, 2), 100<<20, newHash, ""))
			case "symlink":
				must(os.Rename(journal, journal+".saved"))
				must(os.Symlink(journal+".saved", journal))
			case "oversize":
				must(os.Truncate(journal, maxJournalBytes+1))
			case "alias":
				must(os.Link(last, last+".alias"))
			case "moved":
				must(os.Rename(last, last+".saved"))
				must(os.WriteFile(last, []byte(readFile(t, last+".saved")), 0644))
			case "changed":
				must(os.WriteFile(last, []byte(readFile(t, last)+" "), 0644))
			case "row", "extra row", "extra normalized row":
				key := EpisodeKey("Show", 1, 1)
				if kind != "row" {
					key = "other"
				}
				claim := last
				if kind == "extra normalized row" {
					claim = filepath.Dir(last) + "/./" + filepath.Base(last)
				}
				must(db.UpsertEpisode(key, metadb.EpisodeEntry{EpisodeKey: key, Hash: newHash, FilePath: claim}))
			case "disabled":
				db = nil
			case "legacy registry":
				must(os.WriteFile(filepath.Join(dir, "tv_episode_registry.json"), []byte("{}"), 0600))
			case "marker":
				_, err := db.SQL().Exec("UPDATE tv_replacement SET digest=? WHERE id=1", strings.Repeat("0", 64))
				must(err)
			}
			m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
			if !m.cfg.Replacements.Paused() || readFile(t, first) != before || !exists(last) {
				t.Fatal("changed the library despite ambiguous ownership")
			}
			if _, err := m.Remove(t.Context(), RemoveRequest{Path: first}); statusOf(t, err) != http.StatusServiceUnavailable {
				t.Fatal(err)
			}
			if _, err := m.Add(t.Context(), req); statusOf(t, err) != http.StatusServiceUnavailable {
				t.Fatal(err)
			}
			if _, err := m.Inspect(t.Context(), InspectRequest{}); statusOf(t, err) != http.StatusServiceUnavailable {
				t.Fatal(err)
			}
			if _, err := m.SetWarmPolicy(PolicyRequest{}); statusOf(t, err) != http.StatusServiceUnavailable {
				t.Fatal(err)
			}
			if m.dropTorrentIfUnused(t.Context(), newHash) || len(m.cfg.GoStorm.(*replaceEngine).removed) > 0 {
				t.Fatal("removed while held")
			}
			if _, err := m.List("tv"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReplacementCompetingPathAlias(t *testing.T) {
	for _, step := range []string{"prepublication", "stub-2", "committed"} {
		for _, target := range []string{"in-place", "distinct", "new"} {
			for _, alias := range []string{"normalized", "linked season", "linked leaf"} {
				t.Run(step+"/"+target+"/"+alias, func(t *testing.T) {
					dir := t.TempDir()
					m, db, req := setupReplacement(t, dir)
					if step != "prepublication" {
						interruptAt(t, m, req, step)
					}
					season := filepath.Join(m.cfg.TVDir, "Show", "Season.01")
					first := filepath.Join(season, EpisodeFilename("Show", 1, 1, sharedIncoming[:8]))
					old := filepath.Join(season, EpisodeFilename("Show", 1, 2, oldHash[:8]))
					newFile := filepath.Join(season, EpisodeFilename("Show", 1, 3, sharedIncoming[:8]))
					path := map[string]string{"in-place": first, "distinct": old, "new": newFile}[target]
					claim := season + "/./" + filepath.Base(path)
					switch alias {
					case "linked season":
						if err := os.Symlink("Season.01", season+".link"); err != nil {
							t.Fatal(err)
						}
						claim = filepath.Join(season+".link", filepath.Base(path))
					case "linked leaf":
						claim = filepath.Join(season, "alias.mkv")
						if err := os.Symlink(filepath.Base(path), claim); err != nil {
							t.Fatal(err)
						}
					}
					if err := db.UpsertEpisode("other", metadb.EpisodeEntry{Hash: newHash, FilePath: claim}); err != nil {
						t.Fatal(err)
					}
					original := readFile(t, first)
					before := mkvs(t, m.cfg.TVDir)
					rows, err := db.AllEpisodes()
					if err != nil {
						t.Fatal(err)
					}
					if step == "prepublication" {
						m.cfg.Replacements.step = func(s string) error {
							if strings.HasPrefix(s, "stub-") {
								t.Errorf("published despite competing claim at %s", s)
							}
							return nil
						}
						if _, err := m.Add(t.Context(), req); err == nil {
							t.Fatal("published despite competing claim")
						}
					} else {
						m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
					}
					if !m.cfg.Replacements.Paused() || readFile(t, first) != original || !slices.Equal(before, mkvs(t, m.cfg.TVDir)) || len(m.cfg.GoStorm.(*replaceEngine).removed) > 0 {
						t.Fatal("competing claim did not preserve both releases and every sibling")
					}
					after, err := db.AllEpisodes()
					if err != nil || len(rows) != len(after) {
						t.Fatalf("registry changed: %v, %v", after, err)
					}
					for _, row := range rows {
						if !slices.Contains(after, row) {
							t.Fatalf("changed registry row %q", row.EpisodeKey)
						}
					}
				})
			}
		}
	}
}

func TestReplacementUnrelatedClaims(t *testing.T) {
	m, db, req := setupReplacement(t, t.TempDir())
	season := filepath.Join(m.cfg.TVDir, "Show", "Season.01")
	existing := filepath.Join(season, "existing.mkv")
	if err := WriteStub(existing, "http://engine/stream?link="+newHash+"&index=1&play", 100<<20, newHash, ""); err != nil {
		t.Fatal(err)
	}
	original := readFile(t, existing)
	for key, path := range map[string]string{
		"existing":       existing,
		"missing":        filepath.Join(season, "alias.mkv"),
		"missing parent": filepath.Join(m.cfg.TVDir, "Other", "Season.01", "missing.mkv"),
	} {
		if err := db.UpsertEpisode(key, metadb.EpisodeEntry{Hash: newHash, FilePath: path}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Add(t.Context(), req); err != nil || m.cfg.Replacements.Paused() {
		t.Fatalf("unrelated claim blocked publication: %v", err)
	}
	if readFile(t, existing) != original || exists(filepath.Join(season, "alias.mkv")) {
		t.Fatal("changed unrelated files")
	}
	for i := 1; i <= 3; i++ {
		row, ok, err := db.GetEpisode(EpisodeKey("Show", 1, i))
		if err != nil || !ok || row.Hash != sharedIncoming || readStubOnly(row.FilePath).Hash != sharedIncoming {
			t.Fatalf("episode %d: %+v, %v", i, row, err)
		}
	}
}

func TestReplacementCompetingParentTraversal(t *testing.T) {
	for _, step := range []string{"stub-2", "committed"} {
		for _, leafLink := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/leaf-link-%t", step, leafLink), func(t *testing.T) {
				dir := t.TempDir()
				m, db, req := setupReplacement(t, dir)
				interruptAt(t, m, req, step)
				season := filepath.Join(m.cfg.TVDir, "Show", "Season.01")
				name := EpisodeFilename("Show", 1, 3, sharedIncoming[:8])
				link, dest := filepath.Join(m.cfg.TVDir, "link"), "Show/Season.01"
				prefix := dir + "/./tv/link/../Season.01/"
				if step == "committed" {
					name = EpisodeFilename("Show", 1, 2, oldHash[:8])
					link, dest = filepath.Join(m.cfg.TVDir, "Show", "link"), "Season.01/subdir"
					if err := os.Mkdir(filepath.Join(season, "subdir"), 0700); err != nil {
						t.Fatal(err)
					}
					prefix = dir + "/./tv/Show/link/../"
				}
				if err := os.Symlink(dest, link); err != nil {
					t.Fatal(err)
				}
				claim := prefix + name
				if leafLink {
					if err := os.Symlink(name, filepath.Join(season, "alias")); err != nil {
						t.Fatal(err)
					}
					claim = prefix + "alias"
				}
				target, err := os.Stat(filepath.Join(season, name))
				if err != nil {
					t.Fatal(err)
				}
				if alias, err := os.Stat(claim); err != nil || !os.SameFile(target, alias) {
					t.Fatalf("fixture is not a competing claim: %v", err)
				}
				if err := db.UpsertEpisode("other", metadb.EpisodeEntry{Hash: newHash, FilePath: claim}); err != nil {
					t.Fatal(err)
				}
				first := filepath.Join(season, EpisodeFilename("Show", 1, 1, sharedIncoming[:8]))
				original, before := readFile(t, first), mkvs(t, m.cfg.TVDir)
				r := RecoverReplacements(dir, m.cfg.TVDir, db, nil)
				if !r.Paused() || readFile(t, first) != original || !slices.Equal(before, mkvs(t, m.cfg.TVDir)) {
					t.Fatal("competing path changed the pack or failed to pause recovery")
				}
			})
		}
	}
}

func TestReplacementWriteFailure(t *testing.T) {
	for _, step := range []string{"stage-sync", "journal-sync", "journal-dir-sync", "stub-sync", "cleanup-0", "cleanup-1", "retire-sync"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			var invalidated []string
			m.cfg.InvalidateReplacedPath = func(path string) { invalidated = append(invalidated, path) }
			m.cfg.InvalidatePath = func(string) { t.Error("a second registry removal was requested") }
			m.cfg.Replacements.step = func(s string) error {
				if s == step {
					return fmt.Errorf("injected %s", s)
				}
				return nil
			}
			if _, err := m.Add(t.Context(), req); err == nil {
				t.Fatal("write error lost")
			}
			if (step == "stage-sync" || strings.HasPrefix(step, "journal-")) && len(invalidated) != 0 {
				t.Fatal("pre-publication failure stopped playback")
			}
			if step == "stub-sync" && len(invalidated) != 1 {
				t.Fatal("rollback stopped playback of an untouched sibling")
			}
			old := filepath.Join(m.cfg.TVDir, "Show", "Season.01", EpisodeFilename("Show", 1, 2, oldHash[:8]))
			removed := step == "cleanup-1" || step == "retire-sync"
			if slices.Contains(invalidated, old) != removed || exists(old) == removed {
				t.Fatalf("old path invalidations %v, removed = %t", invalidated, removed)
			}
			if removed {
				row, ok, err := db.GetEpisode(EpisodeKey("Show", 1, 2))
				if err != nil || !ok || row.Hash != sharedIncoming || !m.cfg.Replacements.Paused() {
					t.Fatal("lost the committed owner or review hold")
				}
			}
			if m.cfg.Replacements.Paused() {
				if len(m.cfg.GoStorm.(*replaceEngine).removed) > 0 {
					t.Fatal("dropped during uncertain publication")
				}
			} else {
				verifyReplacement(t, m, db, false)
			}
		})
	}
}

func TestReplacementInFlightNoCredentials(t *testing.T) {
	dir := t.TempDir()
	m, _, req := setupReplacement(t, dir)
	req.Magnet = trackerMagnet(req.Hash)
	interruptAt(t, m, req, "prepared")
	data := readFile(t, filepath.Join(dir, journalName))
	if !strings.Contains(data, sharedPrior) || !strings.Contains(data, sharedIncoming) || strings.Contains(data, "passkey") || strings.Contains(data, "announce") {
		t.Fatal("missing identity or stored tracker")
	}
}

func TestReplacementRepeatedInterruptedRollback(t *testing.T) {
	dir := t.TempDir()
	m, db, req := setupReplacement(t, dir)
	old, _, err := db.GetEpisode(EpisodeKey("Show", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	original := readFile(t, old.FilePath)
	if err := os.Chmod(old.FilePath, 0640); err != nil {
		t.Fatal(err)
	}
	interruptAt(t, m, req, "stub-2")
	for i := range 3 {
		r := &ReplacementRecovery{dir: dir, tv: m.cfg.TVDir, db: db}
		stop := errors.New("stop rollback")
		r.step = func(s string) error {
			if s == fmt.Sprintf("cleanup-%d", i) {
				return stop
			}
			return nil
		}
		if _, err := r.reconcile(nil); !errors.Is(err, stop) {
			t.Fatalf("rollback %d: %v", i, err)
		}
	}
	m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
	verifyReplacement(t, m, db, false)
	if fi, err := os.Stat(old.FilePath); err != nil || fi.Mode().Perm() != 0640 || readFile(t, old.FilePath) != original {
		t.Fatalf("rollback lost original bytes or mode: %v", err)
	}
}

func TestReplacementMalformedIntentDespiteMatchingDigest(t *testing.T) {
	for _, kind := range []string{"duplicate field", "duplicate episode", "absolute path", "path alias", "wrong key", "wrong hash", "wrong stream", "wrong prefix", "unknown version", "outside prior", "trailing"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			interruptAt(t, m, req, "stub-1")
			path := filepath.Join(dir, journalName)
			var in replacementIntent
			if err := json.Unmarshal([]byte(readFile(t, path)), &in); err != nil {
				t.Fatal(err)
			}
			first := in.Entries[0].Update.After.FilePath
			data := readFile(t, first)
			e := &in.Entries[1]
			switch kind {
			case "duplicate episode":
				in.Entries = append(in.Entries, *e)
			case "absolute path":
				e.Update.After.FilePath = filepath.Join(dir, "other.mkv")
			case "path alias":
				e.Update.After.FilePath = filepath.Dir(first) + "/./" + filepath.Base(e.Update.After.FilePath)
			case "wrong key":
				e.Update.After.EpisodeKey = "another"
			case "wrong hash":
				e.Update.After.Hash = oldHash
			case "wrong stream":
				e.After.Index++
			case "wrong prefix":
				first := &in.Entries[0]
				first.Before.Hash, first.Backup.Hash, first.Update.Before.Hash = oldHash, oldHash, oldHash
				if in.valid(m.cfg.TVDir) {
					t.Fatal("accepted a different hash prefix for the same path")
				}
			case "unknown version":
				in.Version++
			case "outside prior":
				e.Update.Before.FilePath = filepath.Join(dir, filepath.Base(e.Update.Before.FilePath))
			}
			encoded, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "duplicate field" {
				encoded = append([]byte(`{"Version":1,`), encoded[1:]...)
			}
			if kind == "trailing" {
				encoded = append(encoded, '{', '}')
			}
			if err := os.WriteFile(path, encoded, 0600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			digest, err := journalDigest(root, encoded)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQL().Exec("UPDATE tv_replacement SET digest=? WHERE id=1", digest); err != nil {
				t.Fatal(err)
			}
			if !RecoverReplacements(dir, m.cfg.TVDir, db, nil).Paused() || readFile(t, first) != data {
				t.Fatal("untrusted journal changed a sibling")
			}
		})
	}
}

func TestReplacementDatabaseFailureRollsBackAllStubs(t *testing.T) {
	dir := t.TempDir()
	m, db, req := setupReplacement(t, dir)
	if _, err := db.SQL().Exec(`CREATE TRIGGER reject_second BEFORE INSERT ON tv_episodes WHEN NEW.episode_key='show_s01e02'
		BEGIN SELECT RAISE(FAIL,'injected error'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(t.Context(), req); err == nil {
		t.Fatal("commit error lost")
	}
	verifyReplacement(t, m, db, false)
}

func TestReplacementConcurrentRemovalCannotUnregisterNewOwner(t *testing.T) {
	m, db, req := setupReplacement(t, t.TempDir())
	entered, release := make(chan struct{}), make(chan struct{})
	m.cfg.Replacements.step = func(step string) error {
		if step == "prepared" {
			close(entered)
			<-release
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := m.Add(t.Context(), req); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("before publication: %v", err)
	}
	removed := make(chan error, 1)
	go func() { _, err := m.Remove(t.Context(), RemoveRequest{Hash: oldHash}); removed <- err }()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-removed; statusOf(t, err) != http.StatusNotFound {
		t.Fatal(err)
	}
	verifyReplacement(t, m, db, true)
}

func TestReplacementUnpairedStateNeedsReview(t *testing.T) {
	for _, step := range []string{"journal-dir-sync", "marker-cleared"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			interruptAt(t, m, req, step)
			if !RecoverReplacements(dir, m.cfg.TVDir, db, nil).Paused() {
				t.Fatal("unpaired file allowed writes")
			}
		})
	}
}

func TestReplacementBackupRejectsAmbiguousCredentials(t *testing.T) {
	raw := "https://engine/stream?index=2&link=" + strings.ToUpper(sharedPrior) + "&play"
	line := raw + "\n104857600\n"
	if !safeBackup([]byte(line), "") {
		t.Fatal("valid legacy line refused")
	}
	for _, malformed := range []string{
		strings.Replace(raw, "index=2", "index=2extra", 1),
		strings.Replace(raw, "index=2", "index=02", 1),
		strings.Replace(raw, "index=2", "index=%32", 1),
		strings.Replace(raw, "link=", "link=%61", 1),
		strings.Replace(raw, "link=", "mylink=", 1),
		strings.Replace(raw, "&play", "suffix&play", 1),
		raw + "&index=2", raw + "&%74r=tracking", raw + "&bad=%", raw + "#secret",
		strings.Replace(raw, "engine", "name:password@engine", 1),
	} {
		if safeBackup([]byte(malformed+"\n104857600\n"), "") {
			t.Fatal("ambiguous legacy URL accepted")
		}
	}
	if safeBackup([]byte(`{"url":"`+raw+`",`+"\n"+`"size":104857600,"extra":"private"}`), "") {
		t.Fatal("legacy fallback accepted JSON")
	}
}

func TestReplacementSingleDistinctKeepsShowMetadata(t *testing.T) {
	dir := t.TempDir()
	m, db, req := setupReplacement(t, dir)
	req.Episode, req.FirstAirDate, req.Title = 2, "2025", "SHOW"
	old, _, err := db.GetEpisode(EpisodeKey("Show", 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	old.ShowIMDB = "tt1234567"
	if err := db.UpsertEpisode(old.EpisodeKey, *old); err != nil {
		t.Fatal(err)
	}
	got, err := m.Add(t.Context(), req)
	if err != nil || got.Decision != DecisionReplaced || len(got.Replaced) != 1 || got.Replaced[0].Hash != oldHash || exists(old.FilePath) {
		t.Fatalf("filing = %+v, %v", got, err)
	}
	updated, ok, err := db.GetEpisode(old.EpisodeKey)
	if err != nil || !ok || updated.ShowIMDB != old.ShowIMDB || updated.Hash != req.Hash || readStubOnly(updated.FilePath).FileIndex != 2 {
		t.Fatalf("row=%+v, %v", updated, err)
	}
}

func TestReplacementMissingOldSeason(t *testing.T) {
	for _, reappears := range []bool{false, true} {
		t.Run(fmt.Sprint(reappears), func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			req.Episode, req.FirstAirDate = 2, "2025"
			old, ok, err := db.GetEpisode(EpisodeKey("Show", 1, 2))
			if err != nil || !ok {
				t.Fatal(err)
			}
			season := filepath.Dir(old.FilePath)
			if err := os.Rename(season, season+".saved"); err != nil {
				t.Fatal(err)
			}
			if reappears {
				interruptAt(t, m, req, "stub-0")
				if err := os.Rename(season+".saved", season); err != nil {
					t.Fatal(err)
				}
				dest := m.singleEpisodePath(req, req.Hash)
				if !RecoverReplacements(dir, m.cfg.TVDir, db, nil).Paused() || !exists(old.FilePath) || !exists(dest) {
					t.Fatal("changed the library after old season reappeared")
				}
				return
			}
			got, err := m.Add(t.Context(), req)
			if err != nil || got.Decision != DecisionAdded || len(got.Replaced) != 0 || !exists(filepath.Join(season+".saved", filepath.Base(old.FilePath))) {
				t.Fatalf("missing-season repair = %+v, %v", got, err)
			}
		})
	}
}

func TestReplacementLegacyLineRollsBackExactly(t *testing.T) {
	dir := t.TempDir()
	m, db, req := setupReplacement(t, dir)
	req.Episode = 1
	row, _, err := db.GetEpisode(EpisodeKey("Show", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	line := "https://engine/stream?index=7&link=" + strings.ToUpper(sharedPrior) + "&play\n104857600\n"
	if err := os.WriteFile(row.FilePath, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	interruptAt(t, m, req, "stub-0")
	if RecoverReplacements(dir, m.cfg.TVDir, db, nil).Paused() || readFile(t, row.FilePath) != line {
		t.Fatal("legacy rollback failed")
	}
}

func TestReplacementPreviousDirectory(t *testing.T) {
	for _, step := range []string{"normal", "stub-2", "committed"} {
		for _, kind := range []string{"previous", "empty", "shared release"} {
			t.Run(step+"/"+kind, func(t *testing.T) {
				dir := t.TempDir()
				m, db, req := setupReplacement(t, dir)
				hash := charOtherHash
				if kind == "shared release" {
					hash = oldHash
				}
				path := filepath.Join(t.TempDir(), EpisodeFilename(req.Title, 1, 3, hash[:8]))
				if err := os.WriteFile(path, []byte("outside"), 0600); err != nil {
					t.Fatal(err)
				}
				old := metadb.EpisodeEntry{EpisodeKey: EpisodeKey(req.Title, 1, 3), Hash: hash, FilePath: path, ShowIMDB: "tt1234567"}
				if kind == "empty" {
					old.FilePath = ""
				}
				if err := db.UpsertEpisode(old.EpisodeKey, old); err != nil {
					t.Fatal(err)
				}
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				close(done)
				m.probes = map[string]*activeProbe{resolved: {hash: hash, done: done, cancel: func() {
					t.Error("suspended a probe in the previous directory")
				}}}
				var invalidated []string
				m.cfg.InvalidateReplacedPath = func(path string) { invalidated = append(invalidated, path) }
				if step == "normal" {
					got, err := m.Add(t.Context(), req)
					if err != nil || len(got.Files) != 3 || len(got.Replaced) != 2 {
						t.Fatalf("mixed pack: %+v, %v", got, err)
					}
				} else {
					interruptAt(t, m, req, step)
					m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
				}
				if m.cfg.Replacements.Paused() || readFile(t, path) != "outside" || slices.Contains(invalidated, old.FilePath) || slices.Contains(m.cfg.GoStorm.(*replaceEngine).removed, hash) {
					t.Fatal("touched or retired a previous-directory release")
				}
				row, ok, err := db.GetEpisode(old.EpisodeKey)
				if err != nil || !ok || row.ShowIMDB != old.ShowIMDB {
					t.Fatal("lost old row or metadata")
				}
				if step == "stub-2" {
					if *row != old || len(mkvs(t, m.cfg.TVDir)) != 2 {
						t.Fatal("incomplete rollback")
					}
				} else {
					verifyReplacement(t, m, db, true)
				}
			})
		}
	}
}

func TestReplacementPreviousDirectoryConflict(t *testing.T) {
	for _, kind := range []string{"traversal", "another key", "changed row", "occupied destination", "case alias"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			season := filepath.Join(m.cfg.TVDir, "Show", "Season.01")
			file := EpisodeFilename("Show", 1, 3, charOtherHash[:8])
			old := metadb.EpisodeEntry{EpisodeKey: EpisodeKey("Show", 1, 3), Hash: charOtherHash, FilePath: filepath.Join(t.TempDir(), file)}
			switch kind {
			case "traversal":
				old.FilePath = m.cfg.TVDir + "/../previous/" + file
			case "case alias":
				old.FilePath = filepath.Join(dir, "TV", "Show", "Season.01", file)
			case "occupied destination":
				dest := filepath.Join(season, EpisodeFilename("Show", 1, 3, sharedIncoming[:8]))
				if err := WriteStub(dest, m.streamURL(newHash, 3), 100<<20, newHash, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.UpsertEpisode(old.EpisodeKey, old); err != nil {
				t.Fatal(err)
			}
			if kind == "another key" {
				if err := db.UpsertEpisode("other", old); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "changed row" {
				interruptAt(t, m, req, "stub-2")
				old.QualityScore++
				if err := db.UpsertEpisode(old.EpisodeKey, old); err != nil {
					t.Fatal(err)
				}
			}
			before := mkvs(t, m.cfg.TVDir)
			first := filepath.Join(season, EpisodeFilename("Show", 1, 1, sharedPrior[:8]))
			bytes := readFile(t, first)
			if kind == "changed row" {
				m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
			} else if _, err := m.Add(t.Context(), req); err == nil {
				t.Fatal("accepted uncertain prior")
			}
			if (kind != "occupied destination" && !m.cfg.Replacements.Paused()) || !slices.Equal(before, mkvs(t, m.cfg.TVDir)) || readFile(t, first) != bytes {
				t.Fatal("ambiguous claim failed to preserve the whole pack")
			}
		})
	}
}

func TestReplacementConfiguredStream(t *testing.T) {
	for _, step := range []string{"distinct", "same", "legacy", "stub-0", "committed", "failure"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			m.cfg.GoStormURL = "https://engine.example/base/b"
			req.Episode = 1
			if step == "distinct" {
				req.Episode = 2
			}
			old, ok, err := db.GetEpisode(EpisodeKey("Show", 1, req.Episode))
			if err != nil || !ok {
				t.Fatal(err)
			}
			if step != "legacy" {
				if err := WriteStub(old.FilePath, m.streamURL(old.Hash, req.Episode), 100<<20, old.Hash, ""); err != nil {
					t.Fatal(err)
				}
			}
			original := readFile(t, old.FilePath)
			switch step {
			case "stub-0", "committed":
				interruptAt(t, m, req, step)
				if strings.Contains(readFile(t, filepath.Join(dir, journalName)), "engine.example") {
					t.Fatal("URL in journal")
				}
				m.cfg.Replacements = RecoverReplacements(dir, m.cfg.TVDir, db, nil)
			case "failure":
				m.cfg.Replacements.step = func(s string) error {
					if s == "stub-sync" {
						return errors.New("injected")
					}
					return nil
				}
				if _, err := m.Add(t.Context(), req); statusOf(t, err) != http.StatusInternalServerError {
					t.Fatal(err)
				}
			default:
				if _, err := m.Add(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			row, ok, err := db.GetEpisode(old.EpisodeKey)
			if err != nil || !ok || m.cfg.Replacements.Paused() {
				t.Fatal("row lost or held")
			}
			if step == "stub-0" || step == "failure" {
				if *row != *old || readFile(t, row.FilePath) != original {
					t.Fatal("lost rollback bytes")
				}
			} else if row.Hash != req.Hash || !strings.Contains(readFile(t, row.FilePath), m.cfg.GoStormURL+"/stream?") {
				t.Fatal("incorrect stream after filing")
			}
		})
	}
}

func TestReplacementRejectsUnsafeStreamBase(t *testing.T) {
	const base = "https://engine.example/b"
	for i, wrong := range []string{
		"https://engine.example/other", "https://other.example/b",
		base + "/../b", base + "//b", "https://engine.example/%62",
		"https://name:private@engine.example/b", base + "#", base + "?extra=",
		base + "\\x", base + ";private=value", base + "&private=value",
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			dir := t.TempDir()
			m, db, req := setupReplacement(t, dir)
			req.Episode = 1
			row, _, err := db.GetEpisode(EpisodeKey("Show", 1, 1))
			if err != nil {
				t.Fatal(err)
			}
			m.cfg.GoStormURL = wrong
			if err := WriteStub(row.FilePath, m.streamURL(row.Hash, 1), 100<<20, row.Hash, ""); err != nil {
				t.Fatal(err)
			}
			original := readFile(t, row.FilePath)
			if wrong == "https://engine.example/other" || wrong == "https://other.example/b" {
				m.cfg.GoStormURL = base
			}
			if _, err := m.Add(t.Context(), req); err == nil || readFile(t, row.FilePath) != original || exists(filepath.Join(dir, journalName)) {
				t.Fatal("unsafe or mismatched prefix accepted")
			}
		})
	}
}
