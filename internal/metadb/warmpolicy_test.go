package metadb

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMigration17PersistsOnlyCanonicalColdOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "older.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT, description TEXT);
		INSERT INTO schema_version (version, description) VALUES (16, 'existing schema');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := New(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	var version int
	if err := db.SQL().QueryRow("SELECT version FROM schema_version WHERE version = 17").Scan(&version); err != nil || version != 17 {
		t.Fatalf("schema migration = %d, want 17, err = %v", version, err)
	}
	valid := "0123456789abcdef0123456789abcdef01234567"
	for _, bad := range []string{"", "Z123456789abcdef0123456789abcdef01234567", "A123456789abcdef0123456789abcdef01234567"} {
		if err := db.SetColdRelease(bad, true); err == nil {
			t.Fatalf("stored a noncanonical override %q", bad)
		}
	}
	for range 2 {
		if err := db.SetColdRelease(valid, true); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := db.ColdReleases(); err != nil || !reflect.DeepEqual(got, []string{valid}) {
		t.Fatalf("cold releases = %v, want [%s], err = %v", got, valid, err)
	}
	if err := db.SetColdRelease(valid, false); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ColdReleases(); err != nil || len(got) != 0 {
		t.Fatalf("restoring normal retained an override: %v, err = %v", got, err)
	}
}

func TestColdOverrideWritesSyncBeforeRestoringConnectionSetting(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	_, err = db.SQL().Exec(`
		CREATE TRIGGER cold_insert_sync BEFORE INSERT ON cold_releases
		WHEN (SELECT synchronous FROM pragma_synchronous) < 2
		BEGIN SELECT RAISE(FAIL, 'cold insert requires full synchronization'); END;
		CREATE TRIGGER cold_delete_sync BEFORE DELETE ON cold_releases
		WHEN (SELECT synchronous FROM pragma_synchronous) < 2
		BEGIN SELECT RAISE(FAIL, 'cold delete requires full synchronization'); END;
	`)
	if err != nil {
		t.Fatal(err)
	}
	checkSync := func(want int) {
		t.Helper()
		var got int
		if err := db.SQL().QueryRow("PRAGMA synchronous").Scan(&got); err != nil || got != want {
			t.Fatalf("synchronous = %d, want %d, err = %v", got, want, err)
		}
	}
	const normal = 1
	checkSync(normal)
	const hash = "0123456789abcdef0123456789abcdef01234567"
	if err := db.SetColdRelease(hash, true); err != nil {
		t.Fatal(err)
	}
	checkSync(normal)
	if err := db.SetColdRelease("invalid", true); err == nil {
		t.Fatal("invalid override should fail its database check")
	}
	checkSync(normal)
	if err := db.SetColdRelease(hash, false); err != nil {
		t.Fatal(err)
	}
	checkSync(normal)
}
