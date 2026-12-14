//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSubtitlePassSocket(t *testing.T, dir string, p *subtitlePass) *subtitlePassSocket {
	t.Helper()
	s, err := startSubtitlePassSocket(dir, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close maintenance socket: %v", err)
		}
	})
	return s
}

func dialTestSubtitlePassSocket(t *testing.T, dir string) *net.UnixConn {
	t.Helper()
	c, err := net.DialTimeout("unix", filepath.Join(dir, subtitlePassSocketName), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*net.UnixConn)
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestSubtitlePassSocketRoundTripAndExpectedSnapshotID(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	wanted := make([][32]byte, subtitlePassPriorityLimit)
	for i := range wanted {
		wanted[i][31] = byte(i + 1)
	}
	original := f.deps.inventory
	f.deps.inventory = func(ctx context.Context, source string, limit int, prio [][32]byte, progress func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
		if limit != 0 && (limit != 100 || !slices.Equal(prio, wanted)) {
			t.Errorf("pilot inputs changed on the wire: limit=%d priority count=%d", limit, len(prio))
		}
		return original(ctx, source, limit, prio, progress)
	}
	p := f.open(t)
	s := testSubtitlePassSocket(t, f.dir, p)
	path := filepath.Join(f.dir, subtitlePassSocketName)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("socket type or permissions: %v", info.Mode())
	}

	statusCall := subtitlePassRequest{Action: "status"}
	if status, err := callSubtitlePass(f.dir, statusCall); err != nil || status.State != subtitlePassIdle {
		t.Fatalf("idle status: %+v, %v", status, err)
	}
	start, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: subtitlePassDry, PerKind: 100, Priority: wanted})
	if err != nil || len(start.ID) != 32 || start.State != subtitlePassRunning {
		t.Fatalf("start pilot: %+v, %v", start, err)
	}
	awaitPass(t, p, subtitlePassComplete)
	if status, err := callSubtitlePass(f.dir, statusCall); err != nil || status.ID != start.ID || status.Cursor != 1 {
		t.Fatalf("completed pilot status: %+v, %v", status, err)
	}
	if _, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: subtitlePassDry}); !errors.Is(err, errSubtitlePassConflict) {
		t.Fatalf("replacement without expected ID returned %v", err)
	}
	if status, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: subtitlePassLocal, ID: start.ID}); err != nil || status.Phase != subtitlePassLocal {
		t.Fatalf("start local preparation: %+v, %v", status, err)
	}
	awaitPass(t, p, subtitlePassComplete)
	next, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: subtitlePassDry, ID: start.ID})
	if err != nil || next.ID == start.ID {
		t.Fatalf("replace pilot snapshot: %+v, %v", next, err)
	}
	awaitPass(t, p, subtitlePassComplete)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket survived close: %v", err)
	}
	if _, err := callSubtitlePass(f.dir, statusCall); !errors.Is(err, errSubtitlePassUnavailable) {
		t.Fatalf("closed socket call returned %v", err)
	}
}

func TestSubtitlePassSocketRejectsMalformedRequests(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	p := f.open(t)
	testSubtitlePassSocket(t, f.dir, p)
	const id = "0123456789abcdef0123456789abcdef"
	const digest = "f000000000000000000000000000000000000000000000000000000000000001"
	for _, tc := range []struct{ name, request string }{
		{"second object", `{"action":"status"} {"action":"dry-run"}`},
		{"duplicate key", `{"action":"status","action":"dry-run"}`},
		{"unknown key", `{"action":"status","private-key":"private-value"}`},
		{"null", `{"action":"status","id":null}`},
		{"truncated", `{"action":"dry-run"`},
		{"array", `[{"action":"status"}]`},
		{"oversize", strings.Repeat("x", subtitlePassSocketRequest+1)},
		{"missing id", `{"action":"stop"}`},
		{"wrong id format", `{"action":"stop","id":"invalid"}`},
		{"invalid pilot size", `{"action":"dry-run","per_kind":50001}`},
		{"no budget", `{"action":"bounded-fetch","id":"` + id + `","budget":0}`},
		{"priority without pilot", `{"action":"dry-run","priority":["` + digest + `"]}`},
		{"invalid digest", `{"action":"dry-run","per_kind":100,"priority":["bad"]}`},
		{"zero digest", `{"action":"dry-run","per_kind":100,"priority":["` + strings.Repeat("0", 64) + `"]}`},
		{"duplicate digest", `{"action":"dry-run","per_kind":100,"priority":["` + digest + `","` + digest + `"]}`},
		{"too many digests", `{"action":"dry-run","per_kind":100,"priority":[` + strings.Repeat(`"`+digest+`",`, subtitlePassPriorityLimit) + `"` + digest + `"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialTestSubtitlePassSocket(t, f.dir)
			if _, err := io.WriteString(conn, tc.request); err != nil {
				t.Fatal(err)
			}
			if err := conn.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(conn)
			if err != nil {
				t.Fatal(err)
			}
			var reply subtitlePassWireReply
			if err := json.Unmarshal(data, &reply); err != nil || reply.Error != "invalid" ||
				strings.Contains(string(data), "private") {
				t.Fatalf("unsafe or unexpected rejection: %s (%v)", data, err)
			}
		})
	}
	if status, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: "status"}); err != nil || status.State != subtitlePassIdle {
		t.Fatalf("rejected input changed maintenance state: %+v, %v", status, err)
	}
}

func TestSubtitlePassSocketRecoversStaleWithoutTakingLiveSocket(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	p := f.open(t)
	path := filepath.Join(f.dir, subtitlePassSocketName)
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	if _, err := startSubtitlePassSocket(f.dir, p); !errors.Is(err, errSubtitlePassUnavailable) {
		_ = old.Close()
		t.Fatalf("listener replaced an independently live socket: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("test did not leave a stale socket: %v", err)
	}
	testSubtitlePassSocket(t, f.dir, p)
	if _, err := startSubtitlePassSocket(f.dir, p); !errors.Is(err, errSubtitlePassUnavailable) {
		t.Fatalf("second listener on the guarded state path returned %v", err)
	}
	if _, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: "status"}); err != nil {
		t.Fatalf("stale recovery did not serve requests: %v", err)
	}
}

func TestSubtitlePassSocketRefusesUnsafePaths(t *testing.T) {
	p := subtitlePassFixture(t, 1, 0).open(t)
	state := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	if _, err := startSubtitlePassSocket(link, p); !errors.Is(err, errSubtitlePassUnavailable) {
		t.Fatalf("symlinked state directory returned %v", err)
	}
	if err := os.Chmod(state, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := startSubtitlePassSocket(state, p); !errors.Is(err, errSubtitlePassUnavailable) {
		t.Fatalf("world-writable state directory returned %v", err)
	}
	if err := os.Chmod(state, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, subtitlePassSocketName)
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := startSubtitlePassSocket(state, p); !errors.Is(err, errSubtitlePassUnavailable) {
		t.Fatalf("plain file at socket path returned %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatalf("unexpected change to existing plain file: %q, %v", data, err)
	}
}

func TestSubtitlePassSocketCloseInterruptsIdleConnection(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	p := f.open(t)
	s := testSubtitlePassSocket(t, f.dir, p)
	conn := dialTestSubtitlePassSocket(t, f.dir)
	uid := uint32(os.Geteuid())
	if !subtitlePassSocketPeer(conn, uid) || subtitlePassSocketPeer(conn, uid^1) {
		t.Fatal("kernel credentials did not distinguish the peer UID")
	}
	waitUntil(t, "accepted idle socket", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.current != nil
	})
	closeDone := make(chan error, 1)
	go func() { closeDone <- s.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for the idle socket deadline")
	}
}

func TestSubtitlePassConcurrentShutdownDrainsOneOwner(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	f.deps.inventory = func(ctx context.Context, _ string, _ int, _ [][32]byte, _ func() error) ([]subtitlePassItem, subtitlePassCensus, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil, subtitlePassCensus{}, ctx.Err()
	}
	p := f.open(t)
	p.socket = testSubtitlePassSocket(t, f.dir, p)
	a := newApp()
	a.subtitlePass.Store(p)
	if _, err := callSubtitlePass(f.dir, subtitlePassRequest{Action: subtitlePassDry}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not begin")
	}
	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			a.closeSubtitlePass()
			done <- struct{}{}
		}()
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel the active worker")
	}
	waitUntil(t, "socket cleanup during shutdown", func() bool {
		_, err := os.Lstat(filepath.Join(f.dir, subtitlePassSocketName))
		return errors.Is(err, os.ErrNotExist)
	})
	if a.subtitlePass.Load() != p {
		t.Fatal("shutdown unpublished the pass before its worker drained")
	}
	if _, _, err := p.store.load(t.Context()); err != nil {
		t.Fatalf("checkpoint closed before its worker drained: %v", err)
	}
	select {
	case <-done:
		t.Fatal("one shutdown caller returned before the worker drained")
	default:
	}
	unblock()
	for range 2 {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("competing shutdown callers did not both return")
		}
	}
	if a.subtitlePass.Load() != nil {
		t.Fatal("pass is still published after shutdown")
	}
}
