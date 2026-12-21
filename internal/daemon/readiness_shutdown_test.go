//go:build linux

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/lockmgr"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// Exercise the shutdown coordinator and the mounted helper. Session, state
// and engine steps use the shutdown recorder. An isolated test process lets
// the watchdog stop a stuck mount or unmount without signaling the test suite.
func TestReadinessShutdown(t *testing.T) {
	if os.Getenv("FLODNI_TEST_READINESS_FUSE") != "1" {
		t.Skip("requires disposable Linux FUSE mount")
	}
	const child = "readiness-shutdown-fixture"
	if os.Args[len(os.Args)-1] == child {
		runReadinessShutdown(t)
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestReadinessShutdown$", "-test.v", "--", child)
	cmd.Env = []string{"FLODNI_TEST_READINESS_FUSE=1", "TMPDIR=" + dir}
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "--- PASS: TestReadinessShutdown ") {
		// The watchdog may have interrupted a FUSE call before cleanup.
		if detach := lazyDetach(filepath.Join(dir, "mount")); detach != nil && !errors.Is(detach, os.ErrNotExist) && !errors.Is(detach, syscall.EINVAL) {
			t.Errorf("cleanup after isolated shutdown: %v", detach)
		}
		t.Fatalf("isolated readiness shutdown failed: %v\n%s", err, output)
	}
}

func runReadinessShutdown(t *testing.T) {
	target := helperFixture(t)
	cfg := *gc()
	cfg.FuseMountPath = filepath.Join(os.TempDir(), "mount")
	if err := os.Mkdir(cfg.FuseMountPath, 0700); err != nil {
		t.Fatal(err)
	}
	globalConfig.Store(&cfg)
	metaCache, globalLockManager = cache.NewLRUCache(1<<20, time.Minute), lockmgr.NewLockManager(time.Hour)
	spare, why := readinessLease(GetStateDir())
	if spare == nil {
		t.Fatalf("reserve spare lease: %s", why)
	}
	defer func() { _ = spare.Close() }()

	server := mountShutdownFixture(t)
	entered := make(chan *readinessAttempt, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	supervisor := shutdownSupervisor(entered, release)
	var helper *exec.Cmd
	supervisor.command = func(ctx context.Context) *exec.Cmd {
		helper = testReadinessCommand(ctx)
		return helper
	}
	done := make(chan string, 1)
	go func() { done <- supervisor.check(t.Context(), target) }()
	var attempt *readinessAttempt
	select {
	case attempt = <-entered:
	case result := <-done:
		t.Fatalf("exited before resident callback: %s", result)
	case <-time.After(7 * time.Second):
		t.Fatal("no resident callback")
	}

	recorder := &shutdownRecorder{}
	steps := recorder.stepsFor(true)
	steps.unmount = func() error {
		// The helper's locked thread must still have its inherited lease
		// open at the point where shutdown reaches the busy mount.
		active := shutdownHelperActive(attempt)
		unblock()
		if !active {
			return errors.New("helper no longer active at unmount")
		}
		return server.Unmount()
	}
	steps.detach = func() error { return lazyDetach(cfg.FuseMountPath) }
	code := shutdown(steps, shutdownDeadline, shutdownDetachAfter)
	order, logs := recorder.joined()
	if code != restartExitCode || !strings.HasSuffix(order, ",engine") || strings.Contains(logs, "WARNING") || strings.Contains(logs, "ERROR") {
		t.Fatalf("shutdown exit %d: %s", code, logs)
	}
	select {
	case result := <-done:
		if result != "sampled" {
			t.Fatalf("helper did not drain normally: %s", result)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("helper did not finish")
	}
	if helper == nil || helper.ProcessState == nil || !helper.ProcessState.Success() {
		t.Fatal("helper was not reaped successfully")
	}
	supervisor.slots.mu.Lock()
	active := len(supervisor.slots.active)
	supervisor.slots.mu.Unlock()
	if _, registered := readinessCallers.Load(attempt.tid); registered || active != 0 {
		t.Fatal("shutdown left a registered helper or active slot")
	}

	// Remount against the same state directory. With the spare still held,
	// only the previous helper's slot can admit this new supervisor.
	restarted := mountShutdownFixture(t)
	next := shutdownSupervisor(nil, nil)
	if got := next.check(t.Context(), target); got != "sampled" {
		t.Fatalf("sample after remount: %s", got)
	}
	if err := restarted.Unmount(); err != nil {
		t.Fatal(err)
	}
}

func mountShutdownFixture(t *testing.T) *fuse.Server {
	t.Helper()
	opts := fuseOptions(gc())
	opts.DirectMount = true
	server, err := fs.Mount(gc().FuseMountPath, &VirtualMkvRoot{sourcePath: gc().PhysicalSourcePath}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func shutdownSupervisor(entered chan<- *readinessAttempt, release <-chan struct{}) *readinessSupervisor {
	return &readinessSupervisor{command: testReadinessCommand, register: func(ctx context.Context, tid uint32, item readinessTarget) (*readinessAttempt, bool) {
		a, ok := registerReadiness(ctx, tid, item)
		if !ok {
			return nil, false
		}
		a.mu.Lock()
		a.resident = func(hash string, id int, size, offset int64, p []byte) bool {
			if hash != item.Hash || id != item.FileIndex || size != item.Size || offset != 0 || len(p) != 4096 {
				return false
			}
			if entered != nil {
				select {
				case entered <- a:
				case <-ctx.Done():
					return false
				}
				select {
				case <-release:
				case <-ctx.Done():
					return false
				}
			}
			p[0] = 42
			return true
		}
		a.mu.Unlock()
		return a, true
	}}
}

func shutdownHelperActive(a *readinessAttempt) bool {
	if extra, result := readinessLease(GetStateDir()); extra != nil {
		_ = extra.Close()
		return false
	} else if result != "busy" {
		return false
	}
	// The spare holds slot zero. Check the helper's actual fd 4 against
	// slot one, since a blocked callback alone can outlive a killed helper.
	lease, err := os.Stat(filepath.Join(GetStateDir(), "readiness-1.lock"))
	if err != nil {
		return false
	}
	inherited, err := os.Stat(fmt.Sprintf("/proc/%d/fd/4", a.tid))
	return err == nil && os.SameFile(lease, inherited) && a.ctx.Err() == nil
}
