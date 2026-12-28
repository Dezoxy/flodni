package daemon

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
)

// Exercise kernel name caching independently of playback. A loopback file
// keeps its old descriptor readable, isolating the effect of NotifyEntry.
func TestMountedEpisodeEntries(t *testing.T) {
	if os.Getenv("FLODNI_TEST_EPISODE_FUSE") != "1" {
		t.Skip("requires disposable Linux FUSE mount")
	}
	source, mount := t.TempDir(), t.TempDir()
	root, err := fs.NewLoopbackRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	ttl := 30 * time.Second
	opts := &fs.Options{AttrTimeout: &ttl, EntryTimeout: &ttl, NegativeTimeout: &ttl}
	opts.DirectMount, opts.DirectMountStrict = true, true
	server, err := fs.Mount(mount, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Error(err)
			return
		}
		server.Wait()
	})
	entries := &episodeEntries{source: source, log: slog.Default()}
	entries.root.Store(root.EmbeddedInode())
	rel := "tv/Show/Season.01/Show_S01E01_11111111.mkv"
	path, virtual := filepath.Join(source, rel), filepath.Join(mount, rel)
	missing := func() {
		t.Helper()
		if _, err := os.Stat(virtual); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected a cached miss, got %v", err)
		}
	}
	publish := func(data string) {
		t.Helper()
		if err := os.WriteFile(path+".stage", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".stage", path); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	missing() // tv itself is absent
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	publish("old")
	missing() // the negative lookup actually survived publication
	entries.notify([]string{path})
	held, err := os.Open(virtual)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	before, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}
	publish("replacement")
	entries.notify([]string{path})
	current, err := os.Open(virtual)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = current.Close() }()
	after, err := current.Stat()
	if err != nil || os.SameFile(before, after) || before.Size() != 3 || after.Size() != 11 {
		t.Fatal("reopen did not resolve the replacement")
	}
	for file, want := range map[*os.File]string{held: "old", current: "replacement"} {
		if data, err := io.ReadAll(file); err != nil || string(data) != want {
			t.Fatal("descriptor returned the wrong content")
		}
	}
	if time.Since(start) >= ttl {
		t.Fatal("cache expired during the check")
	}
}
