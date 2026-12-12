package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtKeepsWritesRootedAndSupportsLongNames(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	name := strings.Repeat("x", 246) + ".mkv"
	if err := WriteFileAt(root, name, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(data) != "episode" {
		t.Fatalf("read rooted destination: %q, %v", data, err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAt(root, filepath.Join("escape", "outside.mkv"), []byte("episode"), 0o644); err == nil {
		t.Fatal("write followed a parent outside the root")
	}
	if entries := names(t, outside); len(entries) != 0 {
		t.Fatalf("write changed the outside directory: %v", entries)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")

	if err := WriteFile(path, []byte("one"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("two"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "two" {
		t.Fatalf("content = %q, %v; want two", got, err)
	}
	if n := names(t, dir); len(n) != 1 || n[0] != "a.json" {
		t.Fatalf("directory holds %v, want only a.json", n)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0644 {
		t.Fatalf("mode = %v, want 0644", fi.Mode().Perm())
	}
}

func TestWriteFileFailureLeavesTargetAndNoTemp(t *testing.T) {
	dir := t.TempDir()
	// A directory at the target makes the rename fail after the data is written.
	target := filepath.Join(dir, "stub.mkv")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(target, []byte("new"), 0644); err == nil {
		t.Fatal("expected an error renaming over a directory")
	}
	if n := names(t, dir); len(n) != 1 || n[0] != "stub.mkv" {
		t.Fatalf("directory holds %v, want only stub.mkv", n)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("original content lost: %v", err)
	}
}

func TestWriteFileMissingDirectory(t *testing.T) {
	if err := WriteFile(filepath.Join(t.TempDir(), "nope", "f"), []byte("x"), 0644); err == nil {
		t.Fatal("expected an error for a missing directory")
	}
}

func TestWriteFileKeepModeKeepsExistingMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("old"), 0640); err != nil {
		t.Fatal(err)
	}
	// os.WriteFile is subject to the umask; pin the mode under test.
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileKeepMode(path, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0640 {
		t.Fatalf("mode = %v, want 0640", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Fatalf("content = %q", b)
	}
}

func TestWriteFileKeepModeCreatesMissingFile0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := WriteFileKeepMode(path, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
}
