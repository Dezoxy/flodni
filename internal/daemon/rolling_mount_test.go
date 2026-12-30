package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRollingMountRequiresDistinctExt4Bind(t *testing.T) {
	const entries = "123 1 1:2 / / rw - overlay overlay rw\n222 1 3:4 /private /rolling rw - ext4 /dev/x rw\n"
	for _, tc := range []struct {
		id   uint64
		dir  string
		want bool
	}{
		{222, "/rolling", true},
		{222, "/rolling/sub", false},
		{222, "/other", false},
		{123, "/", false},
		{0, "/rolling", false},
	} {
		if got := rollingMount(strings.NewReader(entries), tc.id, tc.dir); got != tc.want {
			t.Errorf("mount %d, %s: %v", tc.id, tc.dir, got)
		}
	}
	for _, fs := range []string{"overlay", "ext3", "tmpfs", "fuse"} {
		if rollingMount(strings.NewReader(strings.Replace(entries, "ext4", fs, 1)), 222, "/rolling") {
			t.Errorf("accepted filesystem %s", fs)
		}
	}
}

// Exercise the same openat2/statx calls under the CI container's seccomp
// profile. No actual mount or host privileges are needed.
func TestRollingPrivateMarkerAndNoFallback(t *testing.T) {
	useTestGlobals(t)
	dir := t.TempDir()
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if rollingMarker(fd) {
		t.Fatal("accepted missing marker")
	}
	marker := filepath.Join(dir, ".flodni-rolling")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if !rollingMarker(fd) {
		t.Fatal("refused private marker")
	}
	for _, path := range []string{"", ".", "/", dir, dir + "/../", filepath.Join(dir, "absent")} {
		stop := startRollingCache(path, "")
		if _, ok := rollingStats(); ok {
			t.Errorf("opened a non-mount %q", path)
		}
		stop()
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("changed unavailable mount: files %v, err %v", files, err)
	}
	if err := os.Chmod(marker, 0644); err != nil {
		t.Fatal(err)
	}
	if rollingMarker(fd) {
		t.Fatal("accepted readable marker")
	}
	if err := os.Rename(marker, marker+".target"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(marker+".target", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marker+".target", marker); err != nil {
		t.Fatal(err)
	}
	if rollingMarker(fd) {
		t.Fatal("accepted marker symlink")
	}
}

// Requires a disposable ext4 mount with an owner-only directory and
// marker. Never use an existing playback volume as this test fixture.
func TestRollingMountedLifecycle(t *testing.T) {
	dir := os.Getenv("FLODNI_TEST_ROLLING_MOUNT")
	if dir == "" {
		t.Skip("set FLODNI_TEST_ROLLING_MOUNT to a disposable, marked ext4 bind")
	}
	useTestGlobals(t)
	if store := openRollingCache(dir, dir); store != nil {
		_ = store.Close()
		t.Fatal("accepted the warmup device")
	}
	for i := 0; i < 2; i++ {
		stop := startRollingCache(dir, "")
		stats, ready := rollingStats()
		stop()
		if !ready || stats.UsedBytes != 0 || stats.PendingBytes != 0 {
			t.Fatalf("open %d ready=%v stats=%+v", i, ready, stats)
		}
		if _, ok := rollingStats(); ok {
			t.Fatal("store remained available after stop")
		}
	}
}
