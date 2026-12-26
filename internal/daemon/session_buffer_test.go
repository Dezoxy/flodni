package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func bufferFixture(t *testing.T) (*TTFFSession, *MkvHandle, *PlaybackState) {
	t.Helper()
	newTestApp(t)
	useTestGlobals(t)
	resetSessionState(t)
	t.Setenv(plexPollEnv, "")
	s := openAheadSession("/test/a/movie.mkv", 500, 1, 50, 2*time.Minute)
	s.confirmed.Store(true)
	registerPump(t, s.path, false)
	pumpStateFor(s.path).pumpOff.Store(300)
	withAheadSources(t, aheadPieces(true, false), func(string, int64, int64) int64 { return 0 })
	h := readHandle(s.path, s.size)
	h.openHash, h.openID, h.openedAt = s.hash, 1, time.Unix(0, s.openedAt.Load())
	registerHandle(t, h)
	ps := &PlaybackState{Path: s.path, Hash: s.hash, IsHealthy: true}
	app.playbackRegistry.Store(s.path, ps)
	t.Cleanup(func() { app.playbackRegistry.Delete(s.path) })
	return s, h, ps
}

// The first byte after the read is missing and the pump has passed it.
// Inactive readers still contribute to the histogram.
func checkBufferWarnings(t *testing.T, want bool) {
	t.Helper()
	body := scrape(t).Body.String()
	sample := "\nflodni_sessions_min_ahead_bytes "
	gaps := 0
	if want {
		gaps = 1
	}
	if strings.Contains(body, sample) != want || want && !strings.Contains(body, sample+"0\n") ||
		!strings.Contains(body, fmt.Sprintf("\nflodni_sessions_with_pump_gap %d\n", gaps)) ||
		!strings.Contains(body, "\nflodni_session_ahead_bytes_count 1\n") {
		t.Fatalf("want warning evidence %t, got minimum present %t, gap present %t", want,
			strings.Contains(body, sample), strings.Contains(body, "\nflodni_sessions_with_pump_gap 1\n"))
	}
}

func TestActiveBufferWarnings(t *testing.T) {
	s, h, ps := bufferFixture(t)
	s.lastReadAt.Store(time.Now().UnixNano()) // Register also refreshes this on a reopen.
	checkBufferWarnings(t, false)
	fakeReadInner(t, pattern(int(h.size)), 50)
	result, errno := h.Read(t.Context(), make([]byte, 50), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	result.Done()
	checkBufferWarnings(t, true)
	ps.IsStopped = true
	checkBufferWarnings(t, false)
	ps.IsStopped, ps.IsHealthy = false, false
	checkBufferWarnings(t, false)
	ps.IsHealthy, ps.Hash = true, "other"
	checkBufferWarnings(t, false)
	ps.Hash = s.hash
	h.released.Store(true)
	checkBufferWarnings(t, false)
	app.activeHandles.Delete(h)
	checkBufferWarnings(t, false)
	registerHandle(t, h)
	h.released.Store(false)
	s.lastEnd.Store(s.size)
	checkBufferWarnings(t, false)
	s.lastEnd.Store(50)
	withAheadSources(t, aheadPieces(true), func(string, int64, int64) int64 { return 0 })
	checkBufferWarnings(t, false) // Truncated piece map cannot prove an empty buffer.
	if !s.confirmed.Load() {
		t.Fatal("lost historical confirmation")
	}
}

func TestActiveBufferPendingRead(t *testing.T) {
	_, h, _ := bufferFixture(t)
	prev := readInnerCall
	t.Cleanup(func() { readInnerCall = prev })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		checkBufferWarnings(t, true)
		ttffRead(h.path, srcRACacheHit, time.Millisecond, len(dest), off, stallRoleSecond).stage(ctx)
		cancel()
		return fuse.ReadResultData(dest), 0
	}
	if _, errno := h.Read(ctx, make([]byte, 50), 0); errno != syscall.EINTR {
		t.Fatalf("cancelled read returned %v", errno)
	}
	checkBufferWarnings(t, false)
}

func TestActiveBufferPlex(t *testing.T) {
	for _, state := range []string{"playing", "buffering", "paused", "stopped", "unknown"} {
		t.Run(state, func(t *testing.T) {
			s, h, ps := bufferFixture(t)
			var requests atomic.Int32
			plexPollSetup(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = io.WriteString(w, plexPollBody(strings.Replace(plexPollVideo, "paused", state, 1)))
			})
			fakeReadInner(t, pattern(int(h.size)), 50)
			result, errno := h.Read(t.Context(), make([]byte, 50), 0)
			if errno != 0 {
				t.Fatal(errno)
			}
			result.Done()
			checkBufferWarnings(t, false) // Enabled but no poller yet.
			p := installPlexJoin(t, "/test")
			p.refresh(t.Context())
			active := state == "playing" || state == "buffering"
			checkBufferWarnings(t, active)
			if active {
				ps.IsStopped = true
				checkBufferWarnings(t, false)
				ps.IsStopped, ps.IsHealthy = false, false
				s.confirmed.Store(false)
				checkBufferWarnings(t, true)
				if s.confirmed.Load() || playbackConfirmed(s.path) {
					t.Fatal("Plex observation changed playback state")
				}
				if state == "buffering" {
					for _, row := range p.snapshot() {
						if row.State != "unknown" {
							t.Fatal("buffering must not change the Dashboard contract")
						}
					}
				}
				ps.IsHealthy = true
				s.confirmed.Store(true)
				duplicate := &MkvHandle{path: h.path, openID: 2, openHash: h.openHash, openedAt: h.openedAt}
				registerHandle(t, duplicate)
				checkBufferWarnings(t, false)
				duplicate.released.Store(true)
				stale := *p.latest.Load()
				stale.at = time.Now().Add(-2 * dashboardPlexInterval)
				p.latest.Store(&stale)
				checkBufferWarnings(t, false)
			}
			if requests.Load() != 1 {
				t.Fatalf("scrape polled Plex, got %d requests", requests.Load())
			}
		})
	}
}

func TestActiveBufferIdleWindow(t *testing.T) {
	s, h, _ := bufferFixture(t)
	now := time.Now()
	s.lastReadAt.Store(now.UnixNano())
	h.lastRead.Store(now.UnixNano()) // Started a read, not necessarily delivered.
	for _, tc := range []struct {
		age    time.Duration
		active bool
	}{
		{-time.Second, false},
		{0, true},
		{6 * time.Second, true},
		{6*time.Second + time.Nanosecond, false},
	} {
		h.lastDelivery.Store(now.Add(-tc.age).UnixNano())
		views := openSessionViews(now)
		markActiveBufferReaders(now, views)
		if _, ok := minAheadBytes(views); ok != tc.active {
			t.Errorf("last delivery age %v: active %t, want %t", tc.age, ok, tc.active)
		}
	}
}

// Supply the live playback evidence assumed by the coverage and pump tests.
func liveAheadReader(t *testing.T, s *TTFFSession, h *MkvHandle) {
	t.Helper()
	t.Setenv(plexPollEnv, "")
	if gc() == nil {
		useTestGlobals(t)
	}
	if h == nil {
		h = readHandle(s.path, s.size)
		registerHandle(t, h)
	}
	h.openHash = s.hash
	h.lastDelivery.Store(time.Now().UnixNano())
	s.confirmed.Store(true)
	app.playbackRegistry.Store(s.path, &PlaybackState{Path: s.path, Hash: s.hash, IsHealthy: true})
	t.Cleanup(func() { app.playbackRegistry.Delete(s.path) })
}

func TestActiveBufferRetiredSession(t *testing.T) {
	s, h, _ := bufferFixture(t)
	now := time.Now()
	h.lastDelivery.Store(now.UnixNano())
	views := openSessionViews(now)
	s.closed.Store(true)
	markActiveBufferReaders(now, views)
	if views[0].activeReader {
		t.Fatal("the session closed while taking the snapshot")
	}
	next := &TTFFSession{id: s.id + 1, path: s.path, hash: s.hash, size: s.size}
	sessions.Store(s.path, next)
	markActiveBufferReaders(now, views)
	if views[0].activeReader {
		t.Fatal("a replacement session inherited the previous snapshot")
	}
}
