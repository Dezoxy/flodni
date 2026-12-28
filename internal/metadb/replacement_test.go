package metadb

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestVisitEpisodePathsAcrossPages(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.SQL().Exec(`
		WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<1024)
		INSERT INTO tv_episodes (episode_key,quality_score,hash,file_path,source,created)
		SELECT printf('%04d',i),0,'',printf('%04d.mkv',i),'api',0 FROM n
	`); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("competing claim")
	for _, limit := range []int{512, 1025} {
		n := 0
		err := db.VisitEpisodePaths(func(key, path string) error {
			if key != fmt.Sprintf("%04d", n) || path != key+".mkv" {
				t.Fatalf("entry %d = %s, %s", n, key, path)
			}
			if n == limit {
				return stop
			}
			n++
			return nil
		})
		if n != limit || limit == 512 && !errors.Is(err, stop) || limit == 1025 && err != nil {
			t.Fatalf("visited %d entries, err=%v", n, err)
		}
	}
}

func TestVisitEpisodePathsRejectsNonText(t *testing.T) {
	for _, tc := range []struct {
		name, rows string
	}{
		{"mixed page", "SELECT printf('%04d',i), 'path' FROM n WHERE i<511 UNION ALL SELECT X'00', 'path'"},
		{"blob page", "SELECT CAST(printf('%04d',i) AS BLOB), 'path' FROM n"},
		{"duplicate key", "VALUES('same','path'),(CAST('same' AS BLOB),'alias')"},
		{"blob path", "VALUES('key',CAST('path' AS BLOB))"},
		{"null key", "VALUES(NULL,'path')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := New(filepath.Join(t.TempDir(), "state.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.SQL().Exec(`
				WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<511),
				claims(k,p) AS (` + tc.rows + `)
				INSERT INTO tv_episodes (episode_key,quality_score,hash,file_path,source,created)
				SELECT k,0,'',p,'api',0 FROM claims
			`); err != nil {
				t.Fatal(err)
			}
			visits := 0
			err = db.VisitEpisodePaths(func(string, string) error {
				visits++
				if visits > 512 {
					t.Fatal("invalid key repeated the first page")
				}
				return nil
			})
			if err == nil || visits != 0 {
				t.Fatalf("accepted invalid page: visits=%d err=%v", visits, err)
			}
		})
	}
}

func TestReplacementCommitIsAtomicAndDurable(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.SQL().Exec(`
 CREATE TRIGGER check_prepare BEFORE INSERT ON tv_replacement
 WHEN (SELECT synchronous FROM pragma_synchronous)<2
 BEGIN SELECT RAISE(FAIL,'prepare not durable'); END;
 CREATE TRIGGER check_commit BEFORE UPDATE ON tv_replacement
 WHEN (SELECT synchronous FROM pragma_synchronous)<2
 BEGIN SELECT RAISE(FAIL,'commit not durable'); END;
 CREATE TRIGGER check_clear BEFORE DELETE ON tv_replacement
 WHEN (SELECT synchronous FROM pragma_synchronous)<2
 BEGIN SELECT RAISE(FAIL,'clear not durable'); END;
 CREATE TRIGGER fail_second BEFORE INSERT ON tv_episodes WHEN NEW.episode_key='second'
 BEGIN SELECT RAISE(FAIL,'second failed'); END;`); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	first, second := EpisodeUpdate{After: EpisodeEntry{EpisodeKey: "first", Hash: "one"}}, EpisodeUpdate{After: EpisodeEntry{EpisodeKey: "second", Hash: "two"}}
	check := func(want string, committed bool) {
		t.Helper()
		got, phase, err := db.ReplacementMarker()
		if err != nil || got != want || phase != committed {
			t.Fatalf("marker = %q,%t,%v", got, phase, err)
		}
		var sync int
		if err := db.SQL().QueryRow("PRAGMA synchronous").Scan(&sync); err != nil || sync != 1 {
			t.Fatalf("sync = %d, %v", sync, err)
		}
	}
	check("", false)
	if err := db.PrepareReplacement(digest); err != nil {
		t.Fatal(err)
	}
	if db.PrepareReplacement(other) == nil || db.ClearReplacement(other, false) == nil || db.CommitReplacement(other, []EpisodeUpdate{first}) == nil {
		t.Fatal("wrong owner accepted")
	}
	if err := db.CommitReplacement(digest, []EpisodeUpdate{first, second}); err == nil || !strings.Contains(err.Error(), "second failed") {
		t.Fatalf("commit = %v", err)
	}
	if _, found, err := db.GetEpisode("first"); err != nil || found {
		t.Fatalf("partial commit: %t,%v", found, err)
	}
	check(digest, false)
	if err := db.CommitReplacement(digest, []EpisodeUpdate{first}); err != nil {
		t.Fatal(err)
	}
	check(digest, true)
	if row, found, err := db.GetEpisode("first"); err != nil || !found || *row != first.After {
		t.Fatalf("row = %+v,%v", row, err)
	}
	if db.ClearReplacement(digest, false) == nil {
		t.Fatal("wrong phase allowed")
	}
	if err := db.ClearReplacement(digest, true); err != nil {
		t.Fatal(err)
	}
	check("", false)
}
