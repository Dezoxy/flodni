package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEngineSettingsJSONCommitFailure(t *testing.T) {
	dir := t.TempDir()
	withFreshDB(t, dir)
	db := &JsonDB{Path: dir, filenameDelimiter: ".", filenameExtension: ".json", fileMode: 0600, xPathDelimeter: "/"}
	setupDatabaseRouting(NewTDB(), db, true)
	path := filepath.Join(dir, "settings.json")
	const malformed = `{"BitTorr":{"BlockListURL":"synthetic-private-value"}`
	if err := os.WriteFile(path, []byte(malformed), 0600); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	if err := trySetOn(tdb, "Settings", "BitTorr", []byte(`{"CacheSize":123}`)); err == nil {
		t.Fatal("a failed JSON write through the settings router reported success")
	}
	if tdb.Get("Settings", "BitTorr") != nil {
		t.Fatal("a failed JSON write populated the cache")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != malformed {
		t.Fatal("a failed write replaced the unreadable file")
	}
	if !strings.Contains(logs.String(), "invalid JSON") || strings.Contains(logs.String(), "synthetic-private-value") {
		t.Fatal("the diagnostic must identify malformed JSON without its contents")
	}
}

func TestTrySetBTSetsPublishesOnlyCommittedValues(t *testing.T) {
	dir := t.TempDir()
	withFreshDB(t, dir)
	failing := &flakyDB{TDB: NewTDB().(*TDB)}
	setupDatabaseRouting(failing, nil, false)
	old := BTsets
	t.Cleanup(func() { BTsets = old })
	BTsets = DefaultBTSets()
	before := Snapshot()
	next := before
	next.CacheSize *= 2
	failing.fail = true
	if err := TrySetBTSets(&next); err == nil || Snapshot() != before || tdb.Get("Settings", "BitTorr") != nil {
		t.Fatal("uncommitted settings must not be published")
	}
	failing.fail = false
	if err := TrySetBTSets(&next); err != nil || Snapshot() != next || tdb.Get("Settings", "BitTorr") == nil {
		t.Fatal("retry did not publish the saved settings")
	}
}
