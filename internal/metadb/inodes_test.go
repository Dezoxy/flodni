package metadb

import (
	"fmt"
	"testing"
)

// seedInodes inserts n file rows in one transaction; row-by-row commits take too long.
func seedInodes(t *testing.T, d *DB, n int) map[string]bool {
	t.Helper()
	tx, err := d.SQL().Begin()
	if err != nil {
		t.Fatal(err)
	}
	valid := make(map[string]bool, n)
	for i := range n {
		p := fmt.Sprintf("/lib/f%05d.mkv", i)
		if _, err := tx.Exec(`INSERT INTO inodes (type, infohash, file_idx, full_path, basename, inode_value)
			VALUES ('file', ?, 0, ?, ?, ?)`, fmt.Sprintf("h%05d", i), p, pathBase(p), i+1); err != nil {
			t.Fatal(err)
		}
		valid[p] = true
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return valid
}

func filePaths(t *testing.T, d *DB) map[string]bool {
	t.Helper()
	all, err := d.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, e := range all {
		m[e.Type+":"+e.FullPath] = true
	}
	return m
}

// SQLite allows 32766 variables in a statement; a library may hold more files.
func TestPruneMissingWorksPastSQLitesVariableLimit(t *testing.T) {
	d := openTest(t)
	valid := seedInodes(t, d, 33000)
	for _, ghost := range []string{"/lib/f00000.mkv", "/lib/f32999.mkv"} {
		delete(valid, ghost)
	}
	n, err := d.PruneMissing(valid)
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
	left := filePaths(t, d)
	if len(left) != 32998 || left["file:/lib/f00000.mkv"] || left["file:/lib/f32999.mkv"] {
		t.Fatalf("%d rows left", len(left))
	}
}

// Directories are never pruned, an empty set prunes nothing, and paths are compared
// byte for byte: a name that is not UTF-8 is still a valid file.
func TestPruneMissingKeepsDirsAndRawNames(t *testing.T) {
	d := openTest(t)
	raw := "/lib/caf\xe9.mkv"
	for i, p := range []string{raw, "/lib/ghost.mkv"} {
		if err := d.UpsertFile(p, fmt.Sprintf("h%d", i), 0, uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.UpsertDir("lib", 99); err != nil {
		t.Fatal(err)
	}
	if n, err := d.PruneMissing(nil); n != 0 || err != nil {
		t.Fatalf("an empty set pruned %d, %v", n, err)
	}
	if n, err := d.PruneMissing(map[string]bool{raw: true}); n != 1 || err != nil {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	left := filePaths(t, d)
	if !left["file:"+raw] || !left["dir:lib"] || left["file:/lib/ghost.mkv"] {
		t.Fatalf("left %v", left)
	}
}
