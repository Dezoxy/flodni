package warmup

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFilesystemBytes(t *testing.T) {
	base := unix.Statfs_t{Type: unix.EXT4_SUPER_MAGIC, Frsize: 4096, Bsize: 8192, Blocks: 100, Bfree: 32, Bavail: 12}
	if got, ok := filesystemBytes(base); !ok || got != (FilesystemStats{CapacityBytes: 409600, FreeBytes: 131072, AvailableBytes: 49152}) {
		t.Fatalf("fragment size or reserved blocks lost: %+v, %v", got, ok)
	}
	full := base
	full.Bfree, full.Bavail = 0, 0
	if got, ok := filesystemBytes(full); !ok || got.AvailableBytes != 0 || got.FreeBytes != 0 {
		t.Fatalf("full disk should be reported: %+v, %v", got, ok)
	}
	for name, change := range map[string]func(*unix.Statfs_t){
		"FUSE":                   func(fs *unix.Statfs_t) { fs.Type = unix.FUSE_SUPER_MAGIC },
		"no units":               func(fs *unix.Statfs_t) { fs.Frsize = 0 },
		"large units":            func(fs *unix.Statfs_t) { fs.Frsize = 1<<20 + 1 },
		"no blocks":              func(fs *unix.Statfs_t) { fs.Blocks, fs.Bfree, fs.Bavail = 0, 0, 0 },
		"free exceeds capacity":  func(fs *unix.Statfs_t) { fs.Bfree = fs.Blocks + 1 },
		"available exceeds free": func(fs *unix.Statfs_t) { fs.Bavail = fs.Bfree + 1 },
		"unsafe JSON integer":    func(fs *unix.Statfs_t) { fs.Blocks = 1 << 41 },
		"overflow":               func(fs *unix.Statfs_t) { fs.Blocks = 1 << 62 },
	} {
		fs := base
		change(&fs)
		if got, ok := filesystemBytes(fs); ok {
			t.Errorf("%s unexpectedly returned %+v", name, got)
		}
	}
}

func TestFilesystemGuardUnavailable(t *testing.T) {
	for _, g := range []*AllocationGuard{nil, {}, OpenAllocationGuard(t.TempDir(), 2)} {
		if _, ok := g.ObserveFilesystem(); ok {
			t.Fatal("unverified cache filesystem reported")
		}
	}
	g := testUsenetAllocationGuard(t, t.TempDir(), 1<<20)
	g.mu.Lock()
	_, ok := g.ObserveFilesystem()
	g.mu.Unlock()
	if ok {
		t.Fatal("busy guard reported")
	}
	g.indexFDName = indexDescriptorName(int(g.dir.Fd()))
	g.indexMount++
	if _, ok := g.ObserveFilesystem(); ok {
		t.Fatal("different mount accepted")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.ObserveFilesystem(); ok {
		t.Fatal("closed guard reported")
	}
}

func TestFilesystemVerifiedExt4(t *testing.T) {
	mount := os.Getenv("TEST_EXT4_MOUNT")
	if mount == "" {
		t.Skip("set TEST_EXT4_MOUNT to a disposable Docker ext4 volume")
	}
	dir, err := os.MkdirTemp(mount, ".flodni-index-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(dir) }()
	g := OpenAllocationGuard(dir, 2)
	defer func() { _ = g.Close() }()
	before := g.Counters()
	got, ok := g.ObserveFilesystem()
	if !ok || got.CapacityBytes <= 0 || got.CapacityBytes < got.FreeBytes || got.FreeBytes < got.AvailableBytes {
		t.Fatalf("missing or inconsistent ext4 sample: %+v, %v", got, ok)
	}
	if before != g.Counters() {
		t.Fatal("observation changed guard counters")
	}
	// The ancestor can be a symlink even though the guard opens the mount
	// and index themselves with O_NOFOLLOW.
	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Symlink(filepath.Dir(mount), parent); err != nil {
		t.Fatal(err)
	}
	alias := OpenAllocationGuard(filepath.Join(parent, filepath.Base(mount), filepath.Base(dir)), 2)
	defer func() { _ = alias.Close() }()
	if !alias.Snapshot().Available {
		t.Fatal("ancestor symlink prevented guard verification")
	}
	if sample, ok := alias.ObserveFilesystem(); !ok || sample.CapacityBytes != got.CapacityBytes {
		t.Error("verified index under a symlinked ancestor lost its filesystem sample")
	}
	// An unavailable optional baseline must not change allocation checks.
	alias.indexFDName = ""
	if _, ok := alias.ObserveFilesystem(); ok || !alias.Snapshot().Available {
		t.Fatal("missing descriptor name must disable only the observation")
	}
	alias.indexFDName = indexDescriptorName(int(alias.dir.Fd()))
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(dir + ".old") }()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.ObserveFilesystem(); ok {
		t.Fatal("replaced index accepted")
	}
	if _, ok := alias.ObserveFilesystem(); ok {
		t.Fatal("replaced index under a symlinked ancestor accepted")
	}
}
