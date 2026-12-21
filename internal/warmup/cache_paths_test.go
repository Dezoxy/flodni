package warmup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRootedCacheStartupPaths(t *testing.T) {
	base := t.TempDir()
	cwd := filepath.Join(base, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	for _, input := range []string{"nested/cache/", "./relative/cache", "../cache", filepath.Join(base, "absolute", "cache")} {
		dir, err := cleanCacheDir(input)
		if err != nil {
			t.Fatal(err)
		}
		root, existed, err := prepareCacheDir(dir)
		if err != nil || existed {
			t.Fatalf("new directory %q: root=%v existed=%v err=%v", input, root, existed, err)
		}
		_ = root.Close()
		root, existed, err = prepareCacheDir(dir)
		if err != nil || !existed {
			t.Fatalf("existing directory %q: root=%v existed=%v err=%v", input, root, existed, err)
		}
		_ = root.Close()
	}
	for _, path := range []string{"", "/", "another/../outside"} {
		if _, err := cleanCacheDir(path); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("unsafe startup path %q: %v", path, err)
		}
	}
	if err := os.Symlink("/", "fs-root"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareCacheDir("fs-root"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("filesystem root alias was not rejected: %v", err)
	}
	dir, err := cleanCacheDir(".")
	if err != nil || dir != cwd {
		t.Fatalf("working directory rejected: %q, %v", dir, err)
	}
	if err := os.Symlink("../absolute/cache", "ambiguous"); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanCacheDir("ambiguous/../cache"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ambiguous directory alias accepted: %v", err)
	}
	if err := os.Symlink(filepath.Join(cwd, "relative"), "cache-alias"); err != nil {
		t.Fatal(err)
	}
	root, existed, err := prepareCacheDir("cache-alias")
	if err != nil || !existed {
		t.Fatalf("valid cache directory alias: %v, %v", existed, err)
	}
	_ = root.Close()
}

func TestRootedCacheRejectsOutOfTreeAndSymlinkWrites(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		dir := t.TempDir()
		d := &DiskWarmupCache{dir: dir}
		if guarded {
			d.allocation = testAllocationGuard(t, dir, 1<<20)
		}
		outside := filepath.Join(t.TempDir(), "target")
		inside := filepath.Join(dir, "target")
		for _, path := range []string{inside, outside} {
			if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink("target", link); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{outside, dir + "/nested/target", dir + "/../target", dir + "/.", dir + "/.."} {
			if _, err := d.openCacheFile(bad, os.O_WRONLY|os.O_TRUNC, 0600); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("rooted open on %q: %v", bad, err)
			}
			if err := d.removeCacheFile(bad); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("rooted remove on %q: %v", bad, err)
			}
			if err := d.renameCacheFile(inside, bad); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("rooted rename to %q: %v", bad, err)
			}
		}
		if f, err := d.openCacheFile(link, os.O_WRONLY|os.O_TRUNC, 0600); err == nil {
			_ = f.Close()
			t.Fatal("opened an in-cache symbolic link for truncation")
		}
		if err := d.removeCacheFile(link); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{inside, outside} {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "keep" {
				t.Fatalf("unexpected mutation at %q: %q, %v", path, data, err)
			}
		}
	}
}

func TestRootedCacheReadAtRejectsSymlinkWindow(t *testing.T) {
	d := indexCache(t, t.TempDir())
	target := filepath.Join(t.TempDir(), "target")
	denseFile(t, target, 2<<20)
	if err := os.Symlink(target, d.filePath("f", 1)); err != nil {
		t.Fatal(err)
	}
	if got := d.GetAvailableRange("f", 1); got != 0 {
		t.Errorf("a symlink advertised %d bytes of coverage", got)
	}
	buf := make([]byte, 4096)
	if n, err := d.ReadAt("f", 1, buf, 0); n != 0 || err != nil {
		t.Fatalf("a symlink should be a cache miss: n=%d err=%v", n, err)
	}
	denseFile(t, d.filePath("local", 1), 2<<20)
	if n, err := d.ReadAt("local", 1, buf, 0); n != len(buf) || err != nil || buf[0] != 7 {
		t.Fatalf("a regular warmup file should be readable: n=%d err=%v", n, err)
	}
}

func TestRootedCacheMetadataUsesPinnedDirectory(t *testing.T) {
	d := fillEnv(t, newSwarm(fillFile).allArrive())
	d.allocation = testAllocationGuard(t, d.dir, 128*mb)
	head := d.filePath(fillKey.Hash, fillKey.FileIdx)
	tail := d.tailPath(fillKey.Hash, fillKey.FileIdx)
	denseFile(t, head, int(FileSize))
	moved := filepath.Join(t.TempDir(), "index")
	if err := os.Rename(d.dir, moved); err != nil {
		t.Fatal(err)
	}
	if got := d.headSize(head); got != FileSize {
		t.Errorf("head size = %d, want %d", got, FileSize)
	}
	if got := d.GetAvailableRange(fillKey.Hash, fillKey.FileIdx); got != FileSize {
		t.Errorf("head coverage = %d, want %d", got, FileSize)
	}

	req := fillReq()
	req.Trigger = TriggerCatchup
	res, err := d.FillWindows(req)
	if err != nil || res.HeadBytes != 0 || res.TailBytes != TailWarmupSize {
		t.Fatalf("fill missing tail in pinned directory: %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(moved, filepath.Base(tail)+coverSuffix)); err != nil {
		t.Fatalf("tail coverage missing after staged rename: %v", err)
	}
	d.removeHashFiles(fillKey.Hash)
	for _, path := range []string{head, tail, tail + coverSuffix} {
		if _, err := os.Stat(filepath.Join(moved, filepath.Base(path))); !os.IsNotExist(err) {
			t.Errorf("expected removal of %s, got %v", filepath.Base(path), err)
		}
	}
}

func TestRootedCacheCandidateAndEvictionUsePinnedDirectory(t *testing.T) {
	d := evictEnv(t)
	d.allocation = testAllocationGuard(t, d.dir, mb)
	key := FileKey{Hash: candidateHash, FileIdx: 1}
	head := d.filePath(key.Hash, key.FileIdx)
	const size = 4096
	denseFile(t, head, size)
	moved := filepath.Join(t.TempDir(), "index")
	if err := os.Rename(d.dir, moved); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, size)
	if n, err := d.ReadStoredCandidate(t.Context(), key.Hash, key.FileIdx, size, 0, buf); err != nil || n != size || buf[0] != 7 {
		t.Errorf("stored candidate: n=%d err=%v first=%d", n, err, buf[0])
	}
	if got := d.EvictTo(size); got.TotalAfter != size || got.Files != 0 {
		t.Errorf("quota walk of pinned directory: %+v", got)
	}
	oldOpen := IsOpen
	t.Cleanup(func() { IsOpen = oldOpen })
	IsOpen = func(FileKey) bool { return false }
	IsPlayed = func(FileKey) bool { return false }
	if n, reason := d.EvictFile(key, nil); n != size || reason != "" || d.TrackedBytes() != 0 {
		t.Errorf("eviction: bytes=%d reason=%q tracked=%d", n, reason, d.TrackedBytes())
	}
	if _, err := os.Stat(filepath.Join(moved, filepath.Base(head))); !os.IsNotExist(err) {
		t.Errorf("expected removal of pinned head, got %v", err)
	}
}

func TestRootedCacheEvictionKeepsWalkDirectory(t *testing.T) {
	d := evictEnv(t)
	tail := d.tailPath(candidateHash, 1)
	paths := []string{tail, tail + coverSuffix}
	for _, path := range paths {
		denseFile(t, path, 4096)
	}
	moved := filepath.Join(t.TempDir(), "index")
	original := quotaEntryInfo
	t.Cleanup(func() { quotaEntryInfo = original })
	quotaEntryInfo = func(root *os.Root, name string) (os.FileInfo, error) {
		info, err := original(root, name)
		if err != nil {
			return nil, err
		}
		// The walk has seen one window. Give the configured path a new
		// directory before that window and its coverage are unlinked.
		if err := os.Rename(d.dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(d.dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			denseFile(t, path, 1)
		}
		return info, nil
	}
	if got := d.EvictTo(0); got.Files != 1 || got.Bytes != 4096 || got.TotalAfter != 0 {
		t.Fatalf("eviction result: %+v", got)
	}
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(moved, filepath.Base(path))); !os.IsNotExist(err) {
			t.Errorf("expected removal of original %s, got %v", filepath.Base(path), err)
		}
		if info, err := os.Stat(path); err != nil || info.Size() != 1 {
			t.Errorf("replacement %s changed: %v, %v", filepath.Base(path), info, err)
		}
	}
}
