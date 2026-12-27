package daemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/flog"
	"flodni/internal/vfs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

func readinessFixture(t *testing.T) (readinessTarget, *VirtualMkvNode, context.Context) {
	t.Helper()
	useTestGlobals(t)
	newTestApp(t)
	cfg := *gc()
	cfg.PhysicalSourcePath = t.TempDir()
	globalConfig.Store(&cfg)
	target := readinessTarget{
		Hash:      "12345678" + strings.Repeat("a", 24) + "87654321",
		FileIndex: 1, Size: vfs.MinEpisodeFileSize,
		FusePath: "tv/Example (2020)/Season.01/Example_S01E02_12345678.mkv",
	}
	path := filepath.Join(cfg.PhysicalSourcePath, target.FusePath)
	writeStub(t, path, target.Hash, target.Size)
	node := &VirtualMkvNode{vMeta: &vfs.Metadata{Path: path, Size: target.Size, URL: "http://engine/stream?link=" + target.Hash + "&index=1&play"},
		wake: func(context.Context, string, int) error { t.Error("readiness woke the torrent"); return syscall.EIO }}
	return target, node, fuse.NewContext(t.Context(), &fuse.Caller{Pid: 123})
}

func TestReadinessPhysicalIdentity(t *testing.T) {
	target, node, _ := readinessFixture(t)
	if !target.current() {
		t.Fatal("valid short episode unavailable")
	}
	for _, p := range []string{
		"movies/Film_1080p_87654321.mkv",
		"movies/Film_2020_2160p_DV_5.1_REMUX_87654321.mkv",
		"tv/Example/Season.00/Example_S00E100_12345678.mkv",
	} {
		x := target
		x.FusePath = p
		if !x.valid() {
			t.Errorf("valid path refused: %q", p)
		}
	}
	for _, p := range []string{
		"movies/Film_1080p_12345678.mkv",
		"movies/sub/Film_1080p_87654321.mkv",
		"movies/" + strings.Repeat("x", 256) + "_1080p_87654321.mkv",
		"/" + target.FusePath,
		"../" + target.FusePath,
		"tv//" + target.FusePath[3:],
		strings.Replace(target.FusePath, "Example", "Other", 1),
		strings.Replace(target.FusePath, "Season.01", "Season.02", 1),
		strings.Replace(target.FusePath, "S01E02", "S01E00", 1),
		strings.ReplaceAll(target.FusePath, "Example", "a\\b"),
		strings.ReplaceAll(target.FusePath, "Example", ".."),
		strings.ReplaceAll(target.FusePath, "Example", "bad\x00name"),
	} {
		x := target
		x.FusePath = p
		if x.valid() || x.current() {
			t.Errorf("unsafe path accepted: %q", p)
		}
	}
	for _, mutate := range []func(*readinessTarget){
		func(x *readinessTarget) { x.Hash = "short" },
		func(x *readinessTarget) { x.Hash = strings.ToUpper(x.Hash) },
		func(x *readinessTarget) { x.Size = 0 },
		func(x *readinessTarget) { x.FileIndex = 0 },
	} {
		x := target
		mutate(&x)
		if x.valid() {
			t.Errorf("invalid target accepted: %+v", x)
		}
	}
	other := target
	other.FileIndex++
	if other.current() {
		t.Error("wrong index accepted")
	}
	writeStub(t, node.vMeta.Path, target.Hash, target.Size+1)
	if target.current() {
		t.Error("wrong size accepted")
	}
	writeStub(t, node.vMeta.Path, target.Hash[:8]+strings.Repeat("b", 32), target.Size)
	if target.current() {
		t.Error("wrong hash accepted")
	}
	writeStub(t, node.vMeta.Path, target.Hash, target.Size)
	for _, path := range []string{node.vMeta.Path, filepath.Dir(node.vMeta.Path)} {
		if err := os.Rename(path, path+".real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path+".real", path); err != nil {
			t.Fatal(err)
		}
		if target.current() {
			t.Fatal("symlink accepted")
		}
		if err := os.Rename(path, path+".link"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".real", path); err != nil {
			t.Fatal(err)
		}
	}
}

func registeredReadiness(t *testing.T, target readinessTarget, ctx context.Context) *readinessAttempt {
	t.Helper()
	a, ok := registerReadiness(ctx, 123, target)
	if !ok {
		t.Fatal("registration failed")
	}
	t.Cleanup(func() { a.finish() })
	return a
}

func openReadinessFixture(t *testing.T, node *VirtualMkvNode, ctx context.Context) *readinessHandle {
	t.Helper()
	var value [1]byte
	if n, err := node.Getxattr(ctx, "user.flodni.readiness", value[:]); n != 1 || err != 0 || value[0] != '1' {
		t.Fatalf("xattr: %d %v %q", n, err, value)
	}
	raw, flags, err := node.Open(ctx, syscall.O_RDONLY)
	h, ok := raw.(*readinessHandle)
	if !ok || err != 0 || flags != fuse.FOPEN_DIRECT_IO|fuse.FOPEN_KEEP_CACHE {
		t.Fatalf("Open: %T flags=%d %v", raw, flags, err)
	}
	return h
}

func TestReadinessHandleOnlyOneLocalHeaderWithoutPlayback(t *testing.T) {
	target, node, ctx := readinessFixture(t)
	before := plexHandleSeq.Load()
	a := registeredReadiness(t, target, ctx)
	if _, ok := registerReadiness(ctx, 123, target); ok {
		t.Fatal("duplicate registration")
	}
	if _, ok := registerReadiness(ctx, 0, target); ok {
		t.Fatal("zero tid")
	}
	h := openReadinessFixture(t, node, ctx)
	calls := 0
	h.local.resident = func(hash string, id int, size, off int64, p []byte) bool {
		calls++
		if hash != target.Hash || id != target.FileIndex || size != target.Size || off != 0 || len(p) != 4096 {
			t.Error("wrong resident coordinates")
		}
		p[0] = 42
		return true
	}
	buf := make([]byte, 4096)
	if out, err := h.Read(ctx, buf, 0); err != 0 || out.Size() != len(buf) || buf[0] != 42 {
		t.Fatalf("sample: %v", err)
	}
	if a.finish() != "sampled" {
		t.Fatal("header sample unconfirmed")
	}
	if _, err := h.Read(ctx, buf, 0); err == 0 || calls != 1 {
		t.Error("late read")
	}
	if _, err := node.Getxattr(ctx, "user.flodni.readiness", buf); err != syscall.ENODATA {
		t.Error("retained registration")
	}
	path := node.vMeta.Path
	_, played := app.playbackRegistry.Load(path)
	_, measured := sessions.Load(path)
	_, pump := app.activePumps.Load(path)
	if played || measured || pump || plexHandleSeq.Load() != before || globalOpenTracker.IsPathOpen(path) {
		t.Fatal("ordinary playback effects")
	}
}

func TestReadinessRegisteredOpenFailsClosed(t *testing.T) {
	for _, name := range []string{
		"size query only",
		"wrong caller",
		"unrelated attribute",
		"wrong path",
		"subtitle",
		"stale node",
		"stale stub",
		"write",
		"playing",
		"cancelled",
		"second open",
	} {
		t.Run(name, func(t *testing.T) {
			target, node, ctx := readinessFixture(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			a := registeredReadiness(t, target, ctx)
			attr := "user.flodni.readiness"
			if n, err := node.Getxattr(ctx, attr, nil); n != 1 || err != 0 {
				t.Fatal("size query failed")
			}
			var flags uint32
			switch name {
			case "size query only":
			case "wrong caller":
				if _, err := node.Getxattr(fuse.NewContext(ctx, &fuse.Caller{Pid: 124}), attr, make([]byte, 1)); err != syscall.ENODATA {
					t.Fatal("wrong caller armed")
				}
			case "unrelated attribute":
				if _, err := node.Getxattr(ctx, "user.other", make([]byte, 1)); err != syscall.ENODATA {
					t.Fatal("wrong attribute armed")
				}
			case "second open":
				openReadinessFixture(t, node, ctx)
			default:
				if _, err := node.Getxattr(ctx, attr, make([]byte, 1)); err != 0 {
					t.Fatal(err)
				}
				switch name {
				case "wrong path":
					node.vMeta.Path += ".other"
				case "subtitle":
					node.subtitleMount = new(subtitleMount)
				case "stale node":
					node.vMeta.URL += "&index=2"
				case "stale stub":
					writeStub(t, node.vMeta.Path, target.Hash, target.Size+1)
				case "write":
					flags = syscall.O_WRONLY
				case "playing":
					app.activePumps.Store("other", new(NativePumpState))
					defer app.activePumps.Delete("other")
				case "cancelled":
					cancel()
				}
			}
			if h, _, err := node.Open(ctx, flags); h != nil || err == 0 {
				t.Fatalf("ordinary fallback: %T %v", h, err)
			}
			want := "unavailable"
			if name == "playing" {
				want = "playback_guard"
			}
			if got := a.finish(); got != want {
				t.Errorf("failed open = %q, want %q", got, want)
			}
		})
	}
}

func TestReadinessRejectsAmbiguousReads(t *testing.T) {
	for _, name := range []string{"wrong caller", "wrong offset", "short", "oversize", "missing", "stale", "playing", "late playback", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			target, node, ctx := readinessFixture(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			a := registeredReadiness(t, target, ctx)
			h := openReadinessFixture(t, node, ctx)
			off, n := int64(0), 4096
			switch name {
			case "wrong caller":
				ctx = fuse.NewContext(ctx, &fuse.Caller{Pid: 124})
			case "wrong offset":
				off = target.Size / 2
			case "short":
				n--
			case "oversize":
				n++
			case "playing":
				app.activePumps.Store("other", new(NativePumpState))
				defer app.activePumps.Delete("other")
			case "cancelled":
				cancel()
			}
			h.local.resident = func(string, int, int64, int64, []byte) bool {
				switch name {
				case "missing":
					return false
				case "late playback":
					app.activePumps.Store("other", new(NativePumpState))
					t.Cleanup(func() { app.activePumps.Delete("other") })
				case "stale":
					writeStub(t, node.vMeta.Path, target.Hash, target.Size+1)
				default:
					t.Error("invalid read reached storage")
				}
				return true
			}
			if out, err := h.Read(ctx, make([]byte, n), off); out != nil || err == 0 {
				t.Error("invalid read succeeded")
			}
			want := "unavailable"
			switch name {
			case "playing", "late playback":
				want = "playback_guard"
			case "missing":
				want = "missing_header"
			}
			if got := a.finish(); got != want {
				t.Errorf("failed read = %q, want %q", got, want)
			}
		})
	}
}

func TestReadinessFinishDrainsReaderWithoutBlockingOtherRegistrations(t *testing.T) {
	target, node, ctx := readinessFixture(t)
	a := registeredReadiness(t, target, ctx)
	h := openReadinessFixture(t, node, ctx)
	entered, release := make(chan struct{}), make(chan struct{})
	h.local.resident = func(string, int, int64, int64, []byte) bool { close(entered); <-release; return true }
	go func() { _, _ = h.Read(ctx, make([]byte, 4096), 0) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("resident read not reached")
	}
	done := make(chan string, 1)
	go func() { done <- a.finish() }()
	deadline := time.Now().Add(2 * time.Second)
	for readinessFor(ctx) != nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	other, ok := registerReadiness(ctx, 123, target)
	close(release)
	if !ok {
		t.Fatal("registration held across I/O")
	}
	defer other.finish()
	if got := <-done; got != "unavailable" {
		t.Error("late read counted")
	}
	if readinessFor(ctx) != other {
		t.Error("late completion cleared new registration")
	}
}

func TestReadinessLocalSubtitleView(t *testing.T) {
	for _, name := range []string{"projection", "unsupported mp4", "invalid metadata", "missing metadata"} {
		t.Run(name, func(t *testing.T) {
			target, node, ctx := readinessFixture(t)
			node.subtitleMount = newSubtitleMount(true, nil)
			defer node.subtitleMount.cancel()
			a := registeredReadiness(t, target, ctx)
			h := openReadinessFixture(t, node, ctx)
			header, expected := subtitleBenchFixture(t, 0)
			switch name {
			case "unsupported mp4":
				header = subtitleUnsupportedMP4()
			case "invalid metadata":
				header = header[:8]
			}
			data := make([]byte, target.Size)
			copy(data, header)
			if name == "projection" || name == "missing metadata" {
				// Extend the valid Matroska fixture to the virtual episode size with
				// one EBML Void. Trailing zero bytes alone are invalid element IDs.
				padding := data[len(header):]
				padding[0] = 0xec
				binary.BigEndian.PutUint32(padding[1:], 0x10000000|uint32(len(padding)-5))
			}
			h.local.resident = func(_ string, _ int, _, off int64, p []byte) bool {
				if name == "missing metadata" && len(p) != 4096 {
					return false
				}
				return copy(p, data[off:]) == len(p)
			}
			buf := make([]byte, 4096)
			out, err := h.Read(ctx, buf, 0)
			if name == "invalid metadata" || name == "missing metadata" {
				if err == 0 || out != nil || a.finish() != "unavailable" {
					t.Fatal("exposed unverified subtitle view")
				}
				return
			}
			want := bytes.Clone(data[:len(buf)])
			if name == "projection" {
				want = expected[:len(buf)]
			}
			if err != 0 || out == nil || a.finish() != "sampled" || !bytes.Equal(buf, want) {
				t.Fatalf("incorrect subtitle view: %v", err)
			}
		})
	}
}

func TestReadinessStatfsDoesNotLogPaths(t *testing.T) {
	target, _, ctx := readinessFixture(t)
	a := registeredReadiness(t, target, ctx)
	var logs bytes.Buffer
	previous, previousLogger := metaCache, logger
	logger = flog.NewText(&logs)
	metaCache = cache.NewLRUCache(1<<20, time.Minute)
	defer func() { metaCache, logger = previous, previousLogger }()
	root := VirtualMkvRoot{sourcePath: gc().PhysicalSourcePath}
	var stats fuse.StatfsOut
	if err := root.Statfs(ctx, &stats); err != 0 || stats.Bsize == 0 || logs.Len() != 0 {
		t.Fatal("helper statfs failed or emitted diagnostics")
	}
	a.finish()
	var regular fuse.StatfsOut
	if err := root.Statfs(ctx, &regular); err != 0 || regular.Bsize != stats.Bsize || !strings.Contains(logs.String(), root.sourcePath) {
		t.Fatal("ordinary statfs behavior changed")
	}
}

func TestReadinessGetattrFailuresAreQuietOnlyForHelper(t *testing.T) {
	target, _, ctx := readinessFixture(t)
	registeredReadiness(t, target, ctx)
	var logs bytes.Buffer
	previous := logger
	logger = flog.NewText(&logs)
	defer func() { logger = previous }()

	missing := filepath.Join(gc().PhysicalSourcePath, "missing")
	root := VirtualMkvRoot{sourcePath: missing}
	dir := VirtualDirNode{physicalPath: missing}
	for _, tc := range []struct {
		name       string
		getattr    func(context.Context) syscall.Errno
		diagnostic string
	}{
		{"root", func(c context.Context) syscall.Errno { return root.Getattr(c, nil, &fuse.AttrOut{}) }, "ROOT GETATTR ERROR: stat failed for " + missing},
		{"directory", func(c context.Context) syscall.Errno { return dir.Getattr(c, nil, &fuse.AttrOut{}) }, "GETATTR DIR ERROR: " + syscall.ENOENT.Error()},
	} {
		logs.Reset()
		if err := tc.getattr(ctx); err != syscall.ENOENT || logs.Len() != 0 {
			t.Errorf("helper %s getattr returned %v or emitted diagnostics", tc.name, err)
		}
		logs.Reset()
		if err := tc.getattr(t.Context()); err != syscall.ENOENT || !strings.Contains(logs.String(), tc.diagnostic) {
			t.Errorf("ordinary %s getattr error or diagnostic changed", tc.name)
		}
	}
}

func TestReadinessRejectsSpecialStubBeforeOpeningForIO(t *testing.T) {
	target, node, _ := readinessFixture(t)
	path := node.vMeta.Path
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// An O_RDONLY|O_NONBLOCK open would return promptly but still touch the FIFO.
	// Only pinning its inode with O_PATH avoids the open event entirely.
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.InotifyAddWatch(fd, path, unix.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	if target.current() {
		t.Fatal("special stub accepted")
	}
	if _, err := unix.Read(fd, make([]byte, 4096)); err != unix.EAGAIN {
		t.Fatalf("expected no data open, inotify read: %v", err)
	}
}
