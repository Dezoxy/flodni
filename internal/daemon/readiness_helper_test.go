package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/cache"
	"flodni/internal/lockmgr"
	"github.com/hanwen/go-fuse/v2/fs"
	"golang.org/x/sys/unix"
)

func TestReadinessSlotsHoldUntilReaped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var slots readinessSlots
		reap := make(chan struct{})
		stuck := func(ctx context.Context) string {
			<-ctx.Done()
			<-reap // the helper or a FUSE callback is still blocked
			return "sampled"
		}
		healthy := func(context.Context) string { return "sampled" }
		start := time.Now()
		if got := slots.run(t.Context(), "a", stuck); got != "timeout" || time.Since(start) != 5*time.Second {
			t.Fatalf("blocked read = %q after %v", got, time.Since(start))
		}
		if got := slots.run(t.Context(), "a", healthy); got != "busy" {
			t.Errorf("same hash = %q", got)
		}
		if got := slots.run(t.Context(), "b", healthy); got != "sampled" {
			t.Errorf("unrelated job = %q", got)
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan string, 1)
		go func() { done <- slots.run(ctx, "b", stuck) }()
		synctest.Wait()
		cancel()
		if got := <-done; got != "timeout" {
			t.Errorf("cancel = %q", got)
		}
		if got := slots.run(t.Context(), "c", healthy); got != "busy" {
			t.Errorf("overload = %q", got)
		}
		close(reap)
		synctest.Wait()
		if got := slots.run(t.Context(), "a", healthy); got != "sampled" {
			t.Errorf("retry after reap = %q", got)
		}
		if got := slots.run(ctx, "a", healthy); got != "timeout" {
			t.Errorf("already cancelled = %q", got)
		}
	})
}

func TestReadinessPinnedHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synthetic.mkv")
	if err := os.WriteFile(path, make([]byte, 4097), 0600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if got := readPinnedHeader(fd, 4097); got == 0 {
		t.Fatal("read an unmarked inode")
	}
	if err := unix.Setxattr(path, "user.flodni.readiness", []byte("1"), 0); err != nil {
		t.Fatal(err)
	}
	if got := readPinnedHeader(fd, 4096); got != readinessMismatch {
		t.Errorf("wrong size exit = %d", got)
	}
	if got := readPinnedHeader(fd, 4097); got != 0 {
		t.Errorf("header exit = %d", got)
	}
	if err := os.Truncate(path, 1); err != nil {
		t.Fatal(err)
	}
	if got := readPinnedHeader(fd, 1); got != 0 {
		t.Errorf("small file exit = %d", got)
	}
	if got := readMountedHeader(filepath.Dir(path), filepath.Base(path), 1); got == 0 {
		t.Fatal("accepted a regular filesystem carrying a forged marker")
	}
}

func testReadinessCommand(ctx context.Context) *exec.Cmd {
	return exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestReadinessHelperProcess$", "--", readinessHelperArg)
}

func TestReadinessHelperProcess(t *testing.T) {
	if os.Args[len(os.Args)-1] == readinessHelperArg {
		if len(os.Environ()) > 0 {
			os.Exit(99)
		}
		os.Args = []string{os.Args[0], readinessHelperArg}
		Run()
	}
}

func TestReadinessLeaseSurvivesParentClose(t *testing.T) {
	dir := t.TempDir()
	first, result := readinessLease(dir)
	if result != "" {
		t.Fatal(result)
	}
	held, err := unix.Dup(int(first.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, result := readinessLease(dir)
	if result != "" {
		t.Fatal(result)
	}
	defer func() { _ = second.Close() }()
	if _, result := readinessLease(dir); result != "busy" {
		t.Errorf("restart reused an inherited lease: %q", result)
	}
	if err := unix.Close(held); err != nil {
		t.Fatal(err)
	}
	next, result := readinessLease(dir)
	if result != "" {
		t.Fatal(result)
	}
	defer func() { _ = next.Close() }()
	for _, f := range []*os.File{next, second} {
		st, err := f.Stat()
		if err != nil || st.Mode() != 0600 || st.Size() != 0 {
			t.Errorf("bad lease: %v %v", st, err)
		}
	}
	bad := t.TempDir()
	if err := os.Symlink(next.Name(), filepath.Join(bad, "readiness-0.lock")); err != nil {
		t.Fatal(err)
	}
	if _, result := readinessLease(bad); result != "unavailable" {
		t.Errorf("bad state dir: %q", result)
	}
}

func helperFixture(t *testing.T) readinessTarget {
	t.Helper()
	target, _, _ := readinessFixture(t)
	cfg := *gc()
	cfg.RootPath = t.TempDir()
	cfg.FuseMountPath = t.TempDir()
	globalConfig.Store(&cfg)
	if err := os.Mkdir(GetStateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestReadinessReexec(t *testing.T) {
	target := helperFixture(t)
	t.Setenv("FLODNI_READINESS_SENTINEL", "synthetic")
	var called atomic.Bool
	s := readinessSupervisor{command: testReadinessCommand, register: func(ctx context.Context, tid uint32, target readinessTarget) (*readinessAttempt, bool) {
		called.Store(tid != 0)
		return registerReadiness(ctx, tid, target)
	}}
	if got := s.check(t.Context(), target); got != "helper_failure" || !called.Load() {
		t.Fatalf("re-exec against non-FUSE mount = %q, registered = %v", got, called.Load())
	}
	s.command = func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "/absent-test-helper")
	}
	if got := s.check(t.Context(), target); got != "helper_failure" {
		t.Errorf("missing executable = %q", got)
	}
	if got := checkMountedHeader(t.Context(), readinessTarget{}); got != "mismatch" {
		t.Errorf("invalid input = %q", got)
	}
	target.FileIndex++
	if got := s.check(t.Context(), target); got != "mismatch" {
		t.Errorf("stale input = %q", got)
	}
}

// Exercise the real child handshake and failure propagation without a mount.
// Only the failed read and its corresponding callback state are simulated.
func TestReadinessFailedReadEvidence(t *testing.T) {
	if os.Args[len(os.Args)-1] == readinessHelperArg {
		conn := os.NewFile(3, "readiness-child")
		if binary.Write(conn, binary.LittleEndian, uint32(unix.Gettid())) != nil ||
			json.NewDecoder(conn).Decode(new(mountedReadRequest)) != nil {
			os.Exit(readinessSetupFailed)
		}
		os.Exit(readinessUnavailable)
	}
	target := helperFixture(t)
	for _, tc := range []struct {
		step readinessStep
		want string
	}{
		{readinessFailed, "unavailable"},
		{readinessSampled, "unavailable"},
		{readinessGuarded, "playback_guard"},
		{readinessHeaderMissing, "missing_header"},
	} {
		s := readinessSupervisor{
			command: func(ctx context.Context) *exec.Cmd {
				return exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestReadinessFailedReadEvidence$", "--", readinessHelperArg)
			},
			register: func(ctx context.Context, tid uint32, item readinessTarget) (*readinessAttempt, bool) {
				a, ok := registerReadiness(ctx, tid, item)
				if ok {
					a.mu.Lock()
					a.step = tc.step
					a.mu.Unlock()
				}
				return a, ok
			},
		}
		if got := s.check(t.Context(), target); got != tc.want {
			t.Errorf("failed read with step %d = %q, want %q", tc.step, got, tc.want)
		}
	}
}

// Real Linux kernel, mounted Flodni nodes and subprocess. Only resident
// bytes are synthetic. Run inside a disposable container with /dev/fuse.
func TestReadinessMountedHelper(t *testing.T) {
	if os.Getenv("FLODNI_TEST_READINESS_FUSE") != "1" {
		t.Skip("requires disposable Linux FUSE mount")
	}
	target := helperFixture(t)
	other := target
	other.Hash = strings.Repeat("b", 40)
	other.FusePath = strings.Replace(target.FusePath, "12345678", "bbbbbbbb", 1)
	writeStub(t, filepath.Join(gc().PhysicalSourcePath, other.FusePath), other.Hash, other.Size)
	oldCache, oldLocks := metaCache, globalLockManager
	metaCache, globalLockManager = cache.NewLRUCache(1<<20, time.Minute), lockmgr.NewLockManager(time.Hour)
	t.Cleanup(func() { metaCache, globalLockManager = oldCache, oldLocks })
	opts := fuseOptions(gc())
	opts.DirectMount = true
	server, err := fs.Mount(gc().FuseMountPath, &VirtualMkvRoot{sourcePath: gc().PhysicalSourcePath}, opts)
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

	before := plexHandleSeq.Load()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	s := readinessSupervisor{command: testReadinessCommand, register: func(ctx context.Context, tid uint32, item readinessTarget) (*readinessAttempt, bool) {
		a, ok := registerReadiness(ctx, tid, item)
		if !ok {
			return nil, false
		}
		a.mu.Lock()
		a.resident = func(hash string, id int, size, off int64, p []byte) bool {
			if hash != item.Hash || id != item.FileIndex || size != item.Size || off != 0 || len(p) != 4096 {
				return false
			}
			if hash == target.Hash && calls.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-time.After(15 * time.Second):
					return false
				}
			}
			p[0] = 42
			return true
		}
		a.mu.Unlock()
		return a, true
	}}
	done := make(chan string, 1)
	go func() { done <- s.check(t.Context(), target) }()
	select {
	case <-entered:
	case got := <-done:
		t.Fatalf("exited before resident callback: %s", got)
	case <-time.After(7 * time.Second):
		t.Fatal("no resident callback")
	}
	if got := <-done; got != "timeout" {
		t.Fatalf("stuck read = %q", got)
	}
	if got := s.check(t.Context(), target); got != "busy" {
		t.Fatalf("same hash = %q", got)
	}
	if got := s.check(t.Context(), other); got != "sampled" {
		t.Fatalf("unrelated read = %q", got)
	}
	unblock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := s.check(t.Context(), target)
		if got == "sampled" {
			break
		}
		if got != "busy" || time.Now().After(deadline) {
			t.Fatalf("after drain = %q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 2 || plexHandleSeq.Load() != before {
		t.Fatalf("callbacks = %d, playback delta = %d", calls.Load(), plexHandleSeq.Load()-before)
	}
}
