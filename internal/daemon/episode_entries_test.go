package daemon

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

type episodeNotification struct {
	parent uint64
	name   string
}
type episodeCallbacks struct {
	fs.ServerCallbacks
	calls  []episodeNotification
	status fuse.Status
}

func (c *episodeCallbacks) EntryNotify(parent uint64, name string) fuse.Status {
	c.calls = append(c.calls, episodeNotification{parent, name})
	return c.status
}

func TestNotifyEpisodeEntries(t *testing.T) {
	var logs bytes.Buffer
	e := &episodeEntries{source: t.TempDir(), log: slog.New(slog.NewTextHandler(&logs, nil))}
	const name = "Show_S01E01_11111111.mkv"
	path := filepath.Join(e.source, "tv", "Show", "Season.01", name)
	e.notify([]string{path}) // before mounting
	root := &fs.Inode{}
	calls := &episodeCallbacks{}
	ttl := time.Second
	raw := fs.NewNodeFS(root, &fs.Options{NegativeTimeout: &ttl, ServerCallbacks: calls})
	e.root.Store(root)
	lookup := func(parent uint64, name string) fuse.EntryOut {
		t.Helper()
		var out fuse.EntryOut
		if code := raw.Lookup(nil, &fuse.InHeader{NodeId: parent}, name, &out); code != fuse.OK {
			t.Fatal(code)
		}
		return out
	}
	add := func(parent *fs.Inode, name string, mode uint32) *fs.Inode {
		t.Helper()
		child := parent.NewInode(t.Context(), &fs.Inode{}, fs.StableAttr{Mode: mode})
		if !parent.AddChild(name, child, false) {
			t.Fatal("could not attach child")
		}
		return child
	}
	check := func(want ...episodeNotification) {
		t.Helper()
		if !slices.Equal(calls.calls, want) {
			t.Fatalf("notifications = %v, want %v", calls.calls, want)
		}
		calls.calls = nil
	}
	parent, id := root, uint64(1)
	for _, part := range []string{"tv", "Show", "Season.01", name} {
		// A real go-fuse negative lookup has a timeout but no child inode.
		if out := lookup(id, part); out.NodeId != 0 || out.EntryTimeout() != ttl {
			t.Fatal("negative control missing")
		}
		e.notify([]string{path, path})
		check(episodeNotification{id, part})
		if part == name {
			break
		}
		parent = add(parent, part, syscall.S_IFDIR)
		id = lookup(id, part).NodeId
	}
	held := add(parent, name, syscall.S_IFREG)
	sibling := add(parent, "other.mkv", syscall.S_IFREG)
	if lookup(id, name).NodeId == 0 {
		t.Fatal("positive control missing")
	}
	e.notify([]string{path})
	check(episodeNotification{id, name})
	if parent.GetChild(name) != held || parent.GetChild("other.mkv") != sibling {
		t.Fatal("mutated held inode or sibling")
	}

	add(parent, "link", syscall.S_IFLNK)
	e.notify([]string{e.source, e.source + "/../tv/escape.mkv", e.source + "2/tv/other.mkv", e.source + "/movies/movie.mkv",
		e.source + "/tv/Show/../file.mkv", path + "/x.mkv", filepath.Join(filepath.Dir(path), "link", "x.mkv"), path + ".tmp", path + "\x00.mkv"})
	check()
	calls.status = fuse.ENOENT
	e.notify([]string{path})
	check(episodeNotification{id, name})
	if logs.Len() != 0 {
		t.Fatal("uncached names should be silent")
	}
	calls.status = fuse.EIO
	e.notify([]string{path, filepath.Join(filepath.Dir(path), "other.mkv")})
	check(episodeNotification{id, name}, episodeNotification{id, "other.mkv"})
	if !strings.Contains(logs.String(), "failed=2") || strings.Contains(logs.String(), ".mkv") || strings.Contains(logs.String(), e.source) || strings.Count(logs.String(), "\n") != 1 {
		t.Fatal("expected one aggregate warning")
	}
	e.root.Store(nil)
	e.notify([]string{path})
	check()
}
