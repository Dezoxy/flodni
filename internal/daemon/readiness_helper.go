package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	readinessHelperArg   = "--internal-readiness"
	readinessLimit       = 2
	readinessUnavailable = 1  // helper exit codes, never media bytes
	readinessMismatch    = 42 // distinguish from a Go runtime failure (2)
	readinessSetupFailed = 43
)

type readinessSlots struct {
	mu     sync.Mutex
	active map[string]bool
}

// The caller can leave immediately. Only the worker can return its slot,
// after both the helper and any outstanding filesystem callback have exited.
func (s *readinessSlots) run(ctx context.Context, hash string, work func(context.Context) string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return "timeout"
	}
	s.mu.Lock()
	if len(s.active) >= readinessLimit || s.active[hash] {
		s.mu.Unlock()
		return "busy"
	}
	if s.active == nil {
		s.active = make(map[string]bool)
	}
	s.active[hash] = true
	s.mu.Unlock()

	done := make(chan string, 1)
	go func() {
		result := work(ctx)
		s.mu.Lock()
		delete(s.active, hash)
		s.mu.Unlock()
		done <- result
	}()
	select {
	case result := <-done:
		deadline, _ := ctx.Deadline()
		if ctx.Err() == nil && time.Now().Before(deadline) {
			return result
		}
	case <-ctx.Done():
	}
	return "timeout"
}

// The child inherits the open file description. Even if Core restarts
// while SIGKILL is pending in the kernel, the slot remains occupied.
// Close only: an explicit unlock would also release the child's lock.
func readinessLease(dir string) (*os.File, string) {
	for slot := range readinessLimit {
		path := filepath.Join(dir, "readiness-"+strconv.Itoa(slot)+".lock")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
		if err != nil {
			return nil, "unavailable"
		}
		st, err := f.Stat()
		if err != nil || st.Mode() != 0600 || st.Size() != 0 {
			_ = f.Close()
			return nil, "unavailable"
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, ""
		}
		_ = f.Close()
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return nil, "unavailable"
		}
	}
	return nil, "busy"
}

type readinessSupervisor struct {
	slots    readinessSlots
	command  func(context.Context) *exec.Cmd
	register func(context.Context, uint32, readinessTarget) (*readinessAttempt, bool)
}

var mountedReadiness = readinessSupervisor{
	command: func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "/proc/self/exe", readinessHelperArg)
	},
	register: registerReadiness,
}

func checkMountedHeader(ctx context.Context, target readinessTarget) string {
	return mountedReadiness.check(ctx, target)
}

func (s *readinessSupervisor) check(ctx context.Context, target readinessTarget) string {
	if !target.valid() {
		return "mismatch"
	}
	return s.slots.run(ctx, target.Hash, func(ctx context.Context) string {
		lease, result := readinessLease(GetStateDir())
		if lease == nil {
			return result
		}
		defer func() { _ = lease.Close() }()
		if !target.current() {
			return "mismatch"
		}
		return s.sample(ctx, target, lease)
	})
}

type mountedReadRequest struct {
	Mount, Path string
	Size        int64
}

func (s *readinessSupervisor) sample(ctx context.Context, target readinessTarget, lease *os.File) string {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "helper_failure"
	}
	parent := os.NewFile(uintptr(pair[0]), "readiness-parent")
	child := os.NewFile(uintptr(pair[1]), "readiness-child")
	cmd := s.command(ctx)
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{child, lease}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	err = cmd.Start()
	_ = child.Close()
	if err != nil {
		_ = parent.Close()
		return "helper_failure"
	}

	// No mount path goes to the helper until we know its locked thread.
	var tid uint32
	var attempt *readinessAttempt
	if binary.Read(parent, binary.LittleEndian, &tid) == nil && ctx.Err() == nil {
		if a, ok := s.register(ctx, tid, target); ok {
			attempt = a
			err = json.NewEncoder(parent).Encode(mountedReadRequest{gc().FuseMountPath, target.FusePath, target.Size})
		}
	}
	_ = parent.Close()
	waitErr := cmd.Wait()
	if attempt == nil {
		return "helper_failure"
	}
	result := attempt.finish()
	// The helper reports a failed filesystem read with exit 1. Only the
	// registered callback knows whether a guard or missing header caused it.
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == readinessMismatch {
		return "mismatch"
	}
	if err != nil || cmd.ProcessState == nil {
		return "helper_failure"
	}
	if waitErr != nil {
		if cmd.ProcessState.ExitCode() != readinessUnavailable {
			return "helper_failure"
		}
		if result == "sampled" {
			return "unavailable"
		}
		return result
	}
	if result != "sampled" {
		return "unavailable"
	}
	if !target.current() {
		return "mismatch"
	}
	return "sampled"
}

// Private re-exec protocol on fd 3, with the inherited lease on fd 4.
// A direct invocation has no same-executable parent on the private socket.
func readinessHelperMain() int {
	runtime.LockOSThread()
	conn := os.NewFile(3, "readiness-child")
	if conn == nil {
		return readinessSetupFailed
	}
	defer func() { _ = conn.Close() }()
	peer, err := unix.GetsockoptUcred(3, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || int(peer.Pid) != os.Getppid() {
		return readinessSetupFailed
	}
	parent, err := os.Stat("/proc/" + strconv.Itoa(int(peer.Pid)) + "/exe")
	self, selfErr := os.Stat("/proc/self/exe")
	if err != nil || selfErr != nil || !os.SameFile(parent, self) {
		return readinessSetupFailed
	}
	if err := binary.Write(conn, binary.LittleEndian, uint32(unix.Gettid())); err != nil {
		return readinessSetupFailed
	}
	var req mountedReadRequest
	if json.NewDecoder(io.LimitReader(conn, 32<<10)).Decode(&req) != nil {
		return readinessSetupFailed
	}
	return readMountedHeader(req.Mount, req.Path, req.Size)
}

func readMountedHeader(mount, path string, size int64) int {
	if !filepath.IsAbs(mount) || !filepath.IsLocal(path) || filepath.Clean(path) != path || size <= 0 {
		return readinessMismatch
	}
	root, err := unix.Openat2(unix.AT_FDCWD, mount, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return readinessSetupFailed
	}
	defer func() { _ = unix.Close(root) }()
	var stat unix.Statfs_t
	if unix.Fstatfs(root, &stat) != nil || stat.Type != unix.FUSE_SUPER_MAGIC {
		return readinessSetupFailed
	}
	fd, err := unix.Openat2(root, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return readinessUnavailable
	}
	defer func() { _ = unix.Close(fd) }()
	return readPinnedHeader(fd, size)
}

func readPinnedHeader(fd int, size int64) int {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return readinessUnavailable
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != size || size <= 0 {
		return readinessMismatch
	}
	// The marker and the subsequent open must refer to the same inode.
	path := "/proc/self/fd/" + strconv.Itoa(fd)
	var marker [1]byte
	if n, err := unix.Getxattr(path, "user.flodni.readiness", marker[:]); err != nil || n != 1 || marker[0] != '1' {
		return readinessUnavailable
	}
	reader, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return readinessUnavailable
	}
	var header [4096]byte
	want := min(size, int64(len(header)))
	n, readErr := unix.Pread(reader, header[:want], 0)
	if unix.Close(reader) != nil || readErr != nil || int64(n) != want {
		return readinessUnavailable
	}
	return 0
}
