package registry

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/metadb"
)

func testRegistryDB(t *testing.T) *metadb.DB {
	t.Helper()
	root := t.TempDir()
	db, err := metadb.New(filepath.Join(root, "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	oldDir, oldDB := stateDir, registryDB
	SetStateDir(root)
	SetRegistryDB(db)
	t.Cleanup(func() {
		SetRegistryDB(oldDB)
		SetStateDir(oldDir)
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestRegistryRemovalLogsDatabaseErrors(t *testing.T) {
	db := testRegistryDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	oldLogger := logger
	logger = slog.New(slog.NewTextHandler(&output, nil))
	t.Cleanup(func() { logger = oldLogger })

	RemoveFromRegistry(filepath.Join(stateDir, "missing.mkv"))
	if got := output.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "database is closed") {
		t.Fatalf("registry deletion error was not logged: %s", got)
	}
}

func TestRegistryWatchdogKeepsAnEpisodeMovedAfterItsSnapshot(t *testing.T) {
	db := testRegistryDB(t)
	if err := os.WriteFile(GetRegistryPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(stateDir, "missing.mkv")
	if err := db.UpsertEpisode("a-first", metadb.EpisodeEntry{FilePath: missing}); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(stateDir, "old.mkv")
	if err := db.UpsertEpisode("b-replacement", metadb.EpisodeEntry{FilePath: old}); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(stateDir, "replacement.mkv")
	if err := os.WriteFile(replacement, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec("CREATE TABLE replacement_path (file_path TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec("INSERT INTO replacement_path (file_path) VALUES (?)", replacement); err != nil {
		t.Fatal(err)
	}
	// The watchdog takes its snapshot before either DELETE. Deleting either
	// missing path moves the remaining episode to its replacement.
	if _, err := db.SQL().Exec(`
		CREATE TRIGGER simulate_replacement AFTER DELETE ON tv_episodes
		BEGIN
			UPDATE tv_episodes SET file_path = (SELECT file_path FROM replacement_path);
		END;
	`); err != nil {
		t.Fatal(err)
	}

	SyncRegistryWithDisk()

	entries, err := db.AllEpisodes()
	if err != nil || len(entries) != 1 || entries[0].FilePath != replacement {
		t.Fatalf("replacement was lost: %+v, err = %v", entries, err)
	}
}
