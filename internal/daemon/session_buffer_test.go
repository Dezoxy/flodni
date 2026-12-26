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

// Keep the owner on every staged part, as real FUSE reads do.
func serveBufferRead(t *testing.T, h *MkvHandle, off int64) {
	t.Helper()
	prev := readInnerCall
	defer func() { readInnerCall = prev }()
	readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		ttffRead(h.path, srcRACacheHit, time.Millisecond, len(dest), off, stallRoleSecond).stage(ctx)
		return fuse.ReadResultData(dest), 0
	}
	result, errno := h.Read(t.Context(), make([]byte, 50), off)
	if errno != 0 {
		t.Fatal(errno)
	}
	result.Done()
}

func TestActiveBufferWarnings(t *testing.T) {
	s, h, ps := bufferFixture(t)
	s.lastReadAt.Store(time.Now().UnixNano()) // Register also refreshes this on a reopen.
	checkBufferWarnings(t, false)
	serveBufferRead(t, h, 0)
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
	reopened := readHandle(h.path, h.size)
	reopened.openHash, reopened.openID = h.openHash, h.openID+1
	registerHandle(t, reopened)
	checkBufferWarnings(t, false) // Same path, different FUSE open.
	registerHandle(t, h)
	h.released.Store(false)
	serveBufferRead(t, h, 450)
	checkBufferWarnings(t, false)
	serveBufferRead(t, h, 0)
	withAheadSources(t, aheadPieces(true), func(string, int64, int64) int64 { return 0 })
	checkBufferWarnings(t, false) // Truncated piece map cannot prove an empty buffer.
	_, views := dashboardSessions(true)
	if views[0].AheadBytes != nil {
		t.Fatal("unknown coverage reported as empty on Dashboard")
	}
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
		checkBufferWarnings(t, false) // Pending without any previous successful reply.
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
			serveBufferRead(t, h, 0)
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
		s.lastDelivery = deliveredRange{openID: h.openID, off: 0, end: 50, at: now.Add(-tc.age).UnixNano()}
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
	if end := s.lastEnd.Load(); end >= 0 {
		s.lastDelivery = deliveredRange{openID: h.openID, off: max(0, end-1), end: end, at: time.Now().UnixNano()}
	}
	s.confirmed.Store(true)
	app.playbackRegistry.Store(s.path, &PlaybackState{Path: s.path, Hash: s.hash, IsHealthy: true})
	t.Cleanup(func() { app.playbackRegistry.Delete(s.path) })
}

func TestActiveBufferRetiredSession(t *testing.T) {
	s, h, _ := bufferFixture(t)
	now := time.Now()
	s.lastDelivery = deliveredRange{openID: h.openID, off: 0, end: 50, at: now.UnixNano()}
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

func TestActiveBufferCancelledTail(t *testing.T) {
	s, h, ps := bufferFixture(t)
	s.hash, h.openHash, ps.Hash = dashboardTestHash, dashboardTestHash, dashboardTestHash
	prev := readInnerCall
	t.Cleanup(func() { readInnerCall = prev })
	tail, cancel := context.WithCancel(t.Context())
	defer cancel()

	readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		switch off {
		case 0:
			dest = dest[:15] // A second inner read completes this FUSE reply.
		case 50:
			// A foreground read is still waiting, long after the previous
			// delivery. The discarded tail probe must not hide a real hole.
			checkBufferWarnings(t, true)
			now := time.Now().Add(time.Minute)
			views := openSessionViews(now)
			markActiveBufferReaders(now, views)
			if minimum, ok := minAheadBytes(views); !ok || minimum != 0 {
				t.Fatal("blocked read lost its known empty buffer")
			}
			return nil, syscall.EIO
		}
		ttffRead(h.path, srcRACacheHit, time.Millisecond, len(dest), off, stallRoleSecond).stage(ctx)
		if off == 450 {
			cancel()
		}
		return fuse.ReadResultData(dest), 0
	}
	read := func(ctx context.Context, off int64, want syscall.Errno) {
		t.Helper()
		res, errno := h.Read(ctx, make([]byte, 50), off)
		if errno != want {
			t.Fatalf("read at %d: %v, want %v", off, errno, want)
		}
		if res != nil {
			res.Done()
		}
	}
	read(t.Context(), 0, 0)
	read(tail, 450, syscall.EINTR)
	if s.lastEnd.Load() != s.size {
		t.Fatal("test did not reach EOF in TTFF")
	}
	read(t.Context(), 50, syscall.EIO)
	_, views := dashboardSessions(true)
	row := dashboardPlayback(views, nil)[0]
	if row.LastReadOffset == nil || *row.LastReadOffset != 0 || row.LastReadEnd == nil ||
		*row.LastReadEnd != 50 || row.AheadBytes == nil || *row.AheadBytes != 0 {
		t.Fatal("Dashboard lost the complete repaired FUSE reply")
	}
	t.Run("histogram keeps inner position", func(t *testing.T) {
		withAheadSources(t, aheadPieces(true, true, false), func(string, int64, int64) int64 { return 0 })
		body := scrape(t).Body.String()
		if !strings.Contains(body, "\nflodni_sessions_min_ahead_bytes 100\n") ||
			!strings.Contains(body, "\nflodni_session_ahead_bytes_sum 0\n") {
			t.Fatal("gauge and histogram lost their separate measurement positions")
		}
	})
	read(t.Context(), 450, 0)
	checkBufferWarnings(t, false)
	_, views = dashboardSessions(true)
	if end := views[0].LastReadEnd; end == nil || *end != s.size {
		t.Fatal("successful tail read did not report EOF")
	}
}

func TestActiveBufferUnownedReply(t *testing.T) {
	for _, when := range []string{"before first part", "between refills"} {
		t.Run(when, func(t *testing.T) {
			s, h, _ := bufferFixture(t)
			prev := readInnerCall
			t.Cleanup(func() { readInnerCall = prev })
			replace := func() {
				s.closed.Store(true)
				next := openAheadSession(s.path, s.size, 1, -1, 2*time.Minute)
				next.id, next.hash = s.id+1, s.hash
				next.confirmed.Store(true)
			}
			readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
				if off == 0 {
					dest = dest[:15]
					if when == "before first part" {
						replace()
					}
				}
				ttffRead(h.path, srcRACacheHit, time.Millisecond, len(dest), off, stallRoleSecond).stage(ctx)
				if off == 0 && when == "between refills" {
					replace()
				}
				return fuse.ReadResultData(dest), 0
			}
			result, errno := h.Read(t.Context(), make([]byte, 50), 0)
			if errno != 0 {
				t.Fatal(errno)
			}
			result.Done()
			checkBufferWarnings(t, false)
			_, views := dashboardSessions(true)
			if views[0].LastReadEnd != nil || views[0].AheadBytes != nil {
				t.Fatal("repair attributed to the replacement")
			}
		})
	}
}

func TestActiveBufferProjectedReply(t *testing.T) {
	engine := useEngineReadPath(t)
	resetSessionState(t)
	data, track := subtitleViewFixture(t)
	h := engineHandle("/test/projected-range.mkv", int64(len(data)))
	h.openHash, h.openID = h.hash, 1
	h.subtitleView = new(subtitleView)
	useVerifiedSubtitleMetadata(t, engine, data)
	raCache.Put(h.path, 0, h.size-1, data)
	s := openAheadSession(h.path, h.size, h.fileID, -1, time.Minute)
	s.hash = h.hash
	off := int64(track - 2)
	got := readBytes(t, h, 5, off)
	reply := s.deliveredRange()
	if got[2] == data[track] || reply.off != off || reply.end != off+5 {
		t.Fatal("projected reply range included subtitle metadata reads")
	}
	h.subtitleView.settled.Store(&subtitleOutcome{err: syscall.EIO})
	if _, errno := h.Read(t.Context(), make([]byte, 5), h.size-5); errno != syscall.EIO {
		t.Fatalf("failed projection returned %v", errno)
	}
	if s.deliveredRange() != reply {
		t.Fatal("failed subtitle projection advanced the delivered position")
	}
}
