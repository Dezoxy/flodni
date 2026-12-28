package daemon

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/warmup"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// Tests can register a synthetic session without a FUSE handle or RAM source.
func ttffRegister(path string, size int64, hash string, fileIndex int, headReady, tailReady bool) {
	ttffRegisterOpening(path, size, hash, fileIndex, headReady, tailReady, nil, 0).handlePublished()
}

// A synthetic stop exercises the same transition without a live webhook.
func stopPlay(path string) { new(PlaybackState).stopWebhook(path) }

// Tests can record a raw read without a FUSE request.
func ttffRead(path string, src ttffSource, d time.Duration, n int, off int64, role int) deliveryPart {
	return ttffReadParts(context.Background(), path, src, d, n, off, role, nil)
}

type outcomeCounts struct {
	failedStart, interrupted, served, short int64
	failedReads, deep, cache, swarm         int64
}

func playCounts(t *testing.T) outcomeCounts {
	t.Helper()
	body := scrape(t).Body.String()
	value := func(name string) int64 {
		t.Helper()
		_, after, ok := strings.Cut(body, "\n"+name+" ")
		if !ok {
			t.Fatalf("missing series %s", name)
		}
		n, err := strconv.ParseInt(strings.SplitN(after, "\n", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := strings.Count(body, "\nflodni_play_outcomes_total{"); n != 4 {
		t.Fatalf("got %d play outcomes, want 4", n)
	}
	return outcomeCounts{
		value(`flodni_play_outcomes_total{outcome="failed_start"}`),
		value(`flodni_play_outcomes_total{outcome="interrupted"}`),
		value(`flodni_play_outcomes_total{outcome="served"}`),
		value(`flodni_play_outcomes_total{outcome="short"}`),
		value("flodni_play_failed_reads_total"),
		value("flodni_play_first_deep_read_failures_total"),
		value("flodni_play_cache_only_failures_total"),
		value("flodni_play_time_to_first_swarm_byte_seconds_count"),
	}
}

func (before outcomeCounts) check(t *testing.T, want outcomeCounts) {
	t.Helper()
	a := playCounts(t)
	got := outcomeCounts{a.failedStart - before.failedStart, a.interrupted - before.interrupted,
		a.served - before.served, a.short - before.short, a.failedReads - before.failedReads,
		a.deep - before.deep, a.cache - before.cache, a.swarm - before.swarm}
	if got != want {
		t.Errorf("outcome changes = %+v, want %+v", got, want)
	}
}

// Exercise final FUSE delivery, including a discarded prefix on an unfillable read.
func playRead(t *testing.T, src ttffSource, off int64, n int, partial bool, disk *warmup.CheckedOrigins) {
	t.Helper()
	prev := readInnerCall
	defer func() { readInnerCall = prev }()
	readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, at int64) (fuse.ReadResult, syscall.Errno) {
		if at != off {
			// A terminal refill also reaches the outer unfillable-read handler.
			ttffReadFailed(ctx, h.path)
			return nil, syscall.EIO
		}
		if n == 0 {
			return fuse.ReadResultData(nil), 0
		}
		ttffReadParts(ctx, h.path, src, time.Millisecond, n, at, stallRolePrimary, disk).stage(ctx)
		return fuse.ReadResultData(dest[:n]), 0
	}
	want, errno := n, syscall.Errno(0)
	if partial || n == 0 {
		want++
		errno = syscall.EIO
	}
	res, got := readHandle(playPath, 1<<30).Read(t.Context(), make([]byte, want), off)
	if got != errno || got == 0 && (res == nil || res.Size() != n) {
		t.Fatalf("Read at %d = %v, %v, want %d, %v", off, res, got, n, errno)
	}
}

func TestPlayOutcomes(t *testing.T) {
	const deep = 80 << 20
	for _, tc := range []struct {
		name   string
		run    func(*testing.T)
		want   outcomeCounts
		legacy int
	}{
		{"no reads", func(*testing.T) {}, outcomeCounts{short: 1}, 0},
		{"tiny stop", func(t *testing.T) { playRead(t, srcRACacheHit, 0, 100, false, nil) }, outcomeCounts{short: 1}, 0},
		{"zero bytes", func(t *testing.T) { playRead(t, srcFetchBlock, 0, 0, false, nil) }, outcomeCounts{failedStart: 1, failedReads: 1}, 0},
		{"deep threshold", func(t *testing.T) {
			playRead(t, srcRACacheHit, ttffDeepReadOff, 64<<10, false, nil)
		}, outcomeCounts{short: 1}, 0},
		{"deep progress", func(t *testing.T) {
			playRead(t, srcRACacheHit, ttffDeepReadOff, 64<<10+1, false, nil)
		}, outcomeCounts{served: 1}, 1},
		{"below body threshold", func(t *testing.T) {
			playRead(t, srcFetchBlock, 0, 1<<20-1, false, nil)
		}, outcomeCounts{short: 1}, 0},
		{"body threshold", func(t *testing.T) {
			playRead(t, srcFetchBlock, 0, 1<<20, false, nil)
		}, outcomeCounts{served: 1}, 1},
		{"cached header", func(t *testing.T) {
			playRead(t, srcWarmupHead, 0, 2<<20, false, nil)
			playRead(t, srcWarmupHead, 64<<20, 1<<20, false, nil)
			playRead(t, srcFetchBlock, deep, 0, false, nil)
		}, outcomeCounts{failedStart: 1, failedReads: 1, cache: 1}, 1},
		{"failed first deep read", func(t *testing.T) {
			playRead(t, srcWarmupHead, 0, 2<<20, false, nil)
			playRead(t, srcFetchBlock, deep, 0, false, nil)
			playRead(t, srcFetchBlock, deep, 0, false, nil)
		}, outcomeCounts{failedStart: 1, failedReads: 2, deep: 1, cache: 1}, 1},
		{"RAM progress then failure", func(t *testing.T) {
			playRead(t, srcRACacheHit, deep, 1<<20, false, nil)
			playRead(t, srcFetchBlock, deep+1<<20, 0, false, nil)
		}, outcomeCounts{interrupted: 1, failedReads: 1}, 1},
		{"recovered", func(t *testing.T) {
			playRead(t, srcFetchBlock, deep, 0, false, nil)
			playRead(t, srcFetchBlock, deep, 1<<20, false, nil)
		}, outcomeCounts{served: 1, failedReads: 1, deep: 1}, 1},
		{"discarded prefix", func(t *testing.T) {
			playRead(t, srcFetchBlock, deep, 1<<20, true, nil)
		}, outcomeCounts{failedStart: 1, failedReads: 1, deep: 1}, 1},
		{"tail probe only", func(t *testing.T) {
			playRead(t, srcWarmupTail, 1<<30-1<<20, 1<<20, false, nil)
			playRead(t, srcFetchBlock, deep, 0, false, nil)
		}, outcomeCounts{failedStart: 1, failedReads: 1, cache: 1}, 1},
		{"checked repair", func(t *testing.T) {
			sessionActivePeers = func(string) int { t.Fatal("checked repair queried peers"); return 0 }
			playRead(t, srcFetchBlock, deep, 1<<20, false, &warmup.CheckedOrigins{})
		}, outcomeCounts{served: 1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, _ := playEnv(t, true)
			before := playCounts(t)
			start := playStats.start.Count()
			s := playStarted(t)
			s.confirmed.Store(true)
			tc.run(t)
			stopPlay(playPath)
			playRead(t, srcFetchBlock, deep, 0, false, nil) // after the snapshot
			s.closeSession()
			before.check(t, tc.want)
			if got := len(lines()); got != tc.legacy || playStats.start.Count()-start != int64(tc.legacy) {
				t.Errorf("legacy lines = %d, start observations = %d, want %d", got, playStats.start.Count()-start, tc.legacy)
			}
		})
	}
}

func TestPlayOutcomeLifecycle(t *testing.T) {
	for _, order := range []string{"stop first", "close first", "shutdown", "unconfirmed", "stop during close"} {
		t.Run(order, func(t *testing.T) {
			confirmed := order != "unconfirmed"
			playEnv(t, confirmed)
			s := playStarted(t)
			s.confirmed.Store(confirmed)
			s.openedAt.Store(time.Now().Add(-time.Minute).UnixNano())
			before := playCounts(t)
			playRead(t, srcFetchBlock, ttffDeepReadOff, 0, false, nil)
			switch order {
			case "shutdown":
				globalOpenTracker.Inc(rHash, playPath)
				defer globalOpenTracker.Dec(rHash, playPath)
				closeAllSessions()
			case "close first":
				s.closeSession()
			case "stop during close":
				globalOpenTracker.Inc(rHash, playPath)
				defer globalOpenTracker.Dec(rHash, playPath)
				entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				native.ReachabilityOutcome = func(native.Outcome) { close(entered); <-release }
				go func() { defer close(done); s.closeSession() }()
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					close(release)
					t.Fatal("close did not reach the verdict")
				}
				stopPlay(playPath)
				close(release)
				<-done
			default:
				stopPlay(playPath)
				s.closeSession()
			}
			var want outcomeCounts
			if confirmed {
				want = outcomeCounts{failedStart: 1, failedReads: 1, deep: 1}
			}
			before.check(t, want)
			stopPlay(playPath)
			finishAllPlays()
			before.check(t, want)
		})
	}
}

func TestPlayOutcomeResumeAndFirstSwarm(t *testing.T) {
	lines, advance := playEnv(t, true)
	before := playCounts(t)
	_, sumBefore := playStats.firstSwarm.snapshot()
	s := playStarted(t)
	s.confirmed.Store(true)
	globalOpenTracker.Inc(rHash, playPath)
	defer globalOpenTracker.Dec(rHash, playPath)
	playRead(t, srcFetchBlock, ttffDeepReadOff, 0, false, nil)
	s.closeSession()
	before.check(t, outcomeCounts{})
	advance(2 * time.Second)
	playRead(t, srcFetchBlock, 0, 128, false, nil) // no peers
	sessionActivePeers = func(string) int { return 2 }
	advance(time.Second)
	playRead(t, srcFetchBlock, ttffDeepReadOff, 1<<20, false, nil)
	advance(3 * time.Second)
	playRead(t, srcFetchBlock, ttffDeepReadOff+1<<20, 1<<20, false, nil)
	stopPlay(playPath)
	closeAllSessions()
	before.check(t, outcomeCounts{served: 1, failedReads: 1, deep: 1, swarm: 1})
	_, sumAfter := playStats.firstSwarm.snapshot()
	if got := sumAfter - sumBefore; got != (3 * time.Second).Microseconds() {
		t.Errorf("first swarm delay = %d us, want 3000000", got)
	}
	if got := lines(); len(got) != 1 || playFields(t, got[0])["sessions"] != "1" {
		t.Fatalf("legacy play lines: %v", got)
	}
}

// The first deep attempt is chosen by request start, even when a later
// request finishes first. Caller cancellation carries no swarm evidence.
func TestPlayOutcomeOverlappingDeepReads(t *testing.T) {
	playEnv(t, true)
	before := playCounts(t)
	s := playStarted(t)
	s.confirmed.Store(true)
	first := &deliveryRequest{off: ttffDeepReadOff, startedAt: 10}
	second := &deliveryRequest{off: ttffDeepReadOff + 1<<20, startedAt: 20}
	deliveryPart{session: s, src: srcRACacheHit, n: 1 << 20}.stage(context.WithValue(t.Context(), deliveryKey{}, second))
	second.commit(1 << 20)
	h := readHandle(playPath, s.size)
	ctx, cancel := context.WithCancelCause(context.WithValue(t.Context(), deliveryKey{}, first))
	cancel(errFuseReadTimeout)
	h.noteLiveReadTimeout(ctx, 1, native.ErrLiveReadTimeout) // partial engine progress
	h.noteLiveReadTimeout(ctx, 0, context.Canceled)
	h.noteLiveReadTimeout(ctx, 0, native.ErrLiveReadTimeout)
	stopPlay(playPath)
	before.check(t, outcomeCounts{interrupted: 1, failedReads: 1, deep: 1})
}

func TestPlayOutcomeLastReleaseAfterIdleClose(t *testing.T) {
	newTestApp(t)
	useTestGlobals(t)
	playEnv(t, true)
	t.Cleanup(func() { stopTimer(&app.priorityTimers, playPath) })
	s := playStarted(t)
	s.confirmed.Store(true)
	before := playCounts(t)
	first, last := readHandle(playPath, s.size), readHandle(playPath, s.size)
	for _, h := range []*MkvHandle{first, last} {
		h.hash = rHash
		h.countOpen()
		t.Cleanup(h.uncountOpen)
	}
	playRead(t, srcFetchBlock, ttffDeepReadOff, 0, false, nil)
	s.closeSession()
	first.Release(t.Context())
	before.check(t, outcomeCounts{})
	last.Release(t.Context())
	want := outcomeCounts{failedStart: 1, failedReads: 1, deep: 1}
	before.check(t, want)
	stopPlay(playPath)
	finishAllPlays()
	before.check(t, want)
}

func TestPlayOutcomeRapidReplay(t *testing.T) {
	newTestApp(t)
	lines, advance := playEnv(t, false)
	path, _ := playedEnv(t)
	before := playCounts(t)
	s := mustSession(t, path)
	sessionActivePeers = func(string) int { return 1 }
	serve := func(n int) {
		d := deliveryRequest{startedAt: ttffNow().UnixNano()}
		stageRead(context.WithValue(t.Context(), deliveryKey{}, &d), path, srcFetchBlock, time.Millisecond, n, 0, stallRolePrimary)
		d.commit(n)
	}
	postWebhook(t, evPayload("media.play"))
	serve(2 << 20)
	postWebhook(t, evPayload("media.stop"))
	postWebhook(t, evPayload("media.stop")) // duplicate
	serve(3 << 20)                          // a scan between plays
	ttffReadFailed(t.Context(), path)
	postWebhook(t, evPayload("media.play"))
	ttffReadFailed(t.Context(), path)
	postWebhook(t, evPayload("media.resume")) // no fresh transition
	postWebhook(t, evPayload("media.stop"))
	postWebhook(t, evPayload("media.play"))
	advance(2 * time.Second)
	serve(1 << 20)
	postWebhook(t, evPayload("media.stop"))
	if got := mustSession(t, path); got != s || got.bytesRead.Load() != 6<<20 || got.failedReads.Load() != 2 {
		t.Fatal("replay changed the session or its cumulative evidence")
	}
	s.closeSession()
	before.check(t, outcomeCounts{served: 2, failedStart: 1, failedReads: 1, swarm: 2})
	got := lines()
	if len(got) != 2 {
		t.Fatalf("expected two real plays, got %v", got)
	}
	second := playFields(t, got[1])
	wantField(t, second, "bytes_fetch_block", strconv.Itoa(1<<20))
	wantField(t, second, "start_ms", "2000")
}

func TestPlayOutcomeLateWorkStaysWithOldPlay(t *testing.T) {
	for _, cacheOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(cacheOnly), func(t *testing.T) {
			lines, advance := playEnv(t, true)
			s := playStarted(t)
			s.confirmed.Store(true)
			sessionActivePeers = func(string) int { return 1 }
			// A served inner read waits for subtitle projection. A worker for
			// a separate request has not yet reported its failure.
			old := &deliveryRequest{off: ttffDeepReadOff, startedAt: ttffNow().UnixNano()}
			late := &deliveryRequest{off: ttffDeepReadOff, startedAt: ttffNow().UnixNano()}
			fail := &deliveryRequest{off: ttffDeepReadOff, startedAt: ttffNow().UnixNano()}
			stageRead(context.WithValue(t.Context(), deliveryKey{}, old), playPath, srcFetchBlock, time.Millisecond, 1<<20, old.off, stallRolePrimary)
			stopPlay(playPath)
			before := playCounts(t)
			advance(20 * time.Second)
			confirmPlay(playPath, s.hash, true)
			old.commit(1 << 20)
			ttffReadFailed(context.WithValue(t.Context(), deliveryKey{}, fail), playPath)
			stageRead(context.WithValue(t.Context(), deliveryKey{}, late), playPath, srcFetchBlock, 2*time.Second, 1<<20, late.off, stallRolePrimary)
			late.commit(1 << 20)
			if s.stalledNS.Load() != int64(2*time.Second) || s.replay.Load().stalledNS.Load() != 0 {
				t.Error("delayed stall belongs only to the cumulative session")
			}
			want := outcomeCounts{short: 1}
			if cacheOnly {
				d := &deliveryRequest{startedAt: ttffNow().UnixNano()}
				stageRead(context.WithValue(t.Context(), deliveryKey{}, d), playPath, srcWarmupHead, time.Millisecond, 128, 0, stallRolePrimary)
				d.commit(128)
				ttffReadFailed(t.Context(), playPath)
				want = outcomeCounts{failedStart: 1, failedReads: 1, cache: 1}
			}
			stopPlay(playPath)
			s.closeSession()
			before.check(t, want)
			if len(lines()) != 1 || s.deliverySnapshot().FetchBytes != 2<<20 || s.bytesFetchBlock.Load() != 2<<20 || s.failedReads.Load() != 1+want.failedReads {
				t.Errorf("replay changed session evidence or wrote an extra line: %d lines, %d fetch bytes, %d failures", len(lines()), s.bytesFetchBlock.Load(), s.failedReads.Load())
			}
		})
	}
}

func TestPlayOutcomeReplayWatchStartsAtConfirmation(t *testing.T) {
	lines, advance := playEnv(t, true)
	s := playStarted(t)
	s.confirmed.Store(true)
	before := confirmedPlaybackNS.Load()
	serve := func() {
		d := &deliveryRequest{startedAt: ttffNow().UnixNano()}
		stageRead(context.WithValue(t.Context(), deliveryKey{}, d), playPath, srcRACacheHit, 2*time.Second, 1<<20, 0, stallRolePrimary)
		d.commit(1 << 20)
	}
	serve()
	stopPlay(playPath)
	advance(20 * time.Second)
	confirmPlay(playPath, s.hash, true)
	advance(2 * time.Second)
	serve()
	advance(3 * time.Second)
	serve()
	stopPlay(playPath)
	s.closeSession()
	got := lines()
	if len(got) != 2 {
		t.Fatalf("expected two real plays, got %d", len(got))
	}
	fields := playFields(t, got[1])
	wantField(t, fields, "watch_s", "5")
	wantField(t, fields, "stalls", "2")
	wantField(t, fields, "stalled_s", "4")
	if s.watchNS.Load() != int64(25*time.Second) || confirmedPlaybackNS.Load()-before != int64(25*time.Second) {
		t.Error("replay adjusted cumulative session or global watch time")
	}
}

// Pause one stop at a real side effect, after publishing its health change.
type stopLogBarrier struct {
	slog.Handler
	reached, release chan struct{}
}

func (b *stopLogBarrier) Handle(ctx context.Context, record slog.Record) error {
	if strings.HasPrefix(record.Message, "[PLEX] STOP applied") {
		select {
		case <-b.reached:
		default:
			close(b.reached)
			<-b.release
		}
	}
	return b.Handler.Handle(ctx, record)
}

func TestPlayOutcomeStopSideEffectsCannotEndReplay(t *testing.T) {
	newTestApp(t)
	playEnv(t, false)
	path, _ := playedEnv(t)
	before := playCounts(t)
	s := mustSession(t, path)
	postWebhook(t, evPayload("media.play"))
	barrier := &stopLogBarrier{logger.Handler(), make(chan struct{}), make(chan struct{})}
	logger = slog.New(barrier)
	req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(evPayload("media.stop")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handlePlexWebhook(rec, req)
	}()
	select {
	case <-barrier.reached:
	case <-done:
		t.Fatal("stop did not reach the logging barrier")
	}
	replay, cancel := context.WithCancel(t.Context())
	defer cancel()
	pump := &NativePumpState{cancel: cancel}
	func() {
		defer func() { close(barrier.release); <-done }()
		postWebhook(t, evPayload("media.play"))
		app.activePumps.Store(path, pump)
		t.Cleanup(func() { app.activePumps.Delete(path) })
		ttffReadFailed(t.Context(), path)
	}()
	if rec.Code != http.StatusOK || s.playStopped.Load() {
		t.Errorf("delayed stop ended replay, status %d, stopped %v", rec.Code, s.playStopped.Load())
	}
	if current, _ := app.activePumps.Load(path); current != pump || replay.Err() != nil {
		t.Error("delayed stop cancelled the replay pump")
	}
	postWebhook(t, evPayload("media.stop"))
	if _, active := app.activePumps.Load(path); active || replay.Err() == nil {
		t.Error("the replay's own stop did not cancel its pump")
	}
	s.closeSession()
	before.check(t, outcomeCounts{short: 1, failedStart: 1, failedReads: 1})
}

func TestPlayOutcomeConfirmBeforeHandoffWait(t *testing.T) {
	playEnv(t, false)
	s := playStarted(t)
	ps := &PlaybackState{Path: s.path}
	wait := make(chan struct{})
	e := earlyPlexStarts{pending: map[string]*earlyPlexStart{s.path: {done: wait}}}
	done := make(chan bool, 1)
	go func() { done <- e.confirmMatched(s.path, ps, time.Now(), true) }()
	defer func() {
		close(wait)
		if !<-done {
			t.Error("initial match did not start a play")
		}
	}()
	waitUntil(t, "matched health transition", ps.GetStatus)
	if !s.confirmed.Load() {
		t.Error("confirmed session missing while webhook waits for handoff")
	}
}

func TestPlayOutcomeDelayedTimeoutKeepsOriginalSession(t *testing.T) {
	for _, next := range []string{"reopen", "closed", "replacement"} {
		t.Run(next, func(t *testing.T) {
			playEnv(t, true)
			s := playStarted(t)
			s.confirmed.Store(true)
			h := readHandle(playPath, s.size)
			prev := readInnerCall
			defer func() { readInnerCall = prev }()
			var worker context.Context
			readInnerCall = func(_ *MkvHandle, ctx context.Context, _ []byte, _ int64) (fuse.ReadResult, syscall.Errno) {
				var cancel context.CancelCauseFunc
				worker, cancel = context.WithCancelCause(ctx)
				cancel(errFuseReadTimeout)
				return nil, syscall.EINTR
			}
			if _, errno := h.Read(t.Context(), make([]byte, 4096), ttffDeepReadOff); errno != syscall.EINTR {
				t.Fatalf("interrupted read returned %v", errno)
			}
			if next != "reopen" {
				stopPlay(playPath)
				s.closeSession()
			}
			before := playCounts(t)
			if next != "closed" {
				ttffRegister(playPath, s.size, s.hash, s.fileIndex, false, false)
			}
			h.noteLiveReadTimeout(worker, 0, native.ErrLiveReadTimeout)
			if next == "closed" {
				if _, ok := sessions.Load(playPath); ok {
					t.Error("delayed timeout resurrected a closed session")
				}
				before.check(t, outcomeCounts{})
				return
			}
			current := mustSession(t, playPath)
			stopPlay(playPath)
			current.closeSession()
			if next == "reopen" {
				if current != s || current.failedReads.Load() != 1 {
					t.Error("same-session reopen lost its timeout")
				}
				before.check(t, outcomeCounts{failedStart: 1, failedReads: 1, deep: 1})
			} else {
				if current == s || current.failedReads.Load() != 0 || current.readFailed.Load() {
					t.Error("old timeout changed the replacement session's verdict")
				}
				before.check(t, outcomeCounts{short: 1})
			}
		})
	}
}

func TestPlayOutcomeReadResumesAfterInflightClose(t *testing.T) {
	newTestApp(t)
	playEnv(t, false)
	s := playStarted(t)
	h := readHandle(s.path, s.size)
	prev := readInnerCall
	defer func() { readInnerCall = prev }()
	readInnerCall = func(_ *MkvHandle, ctx context.Context, dst []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		if s.inflight.Load() != 1 {
			t.Fatal("request did not start in the original session")
		}
		s.closeSession() // idle cleanup before the first post-pause reply
		stageRead(ctx, s.path, srcFetchBlock, 2*time.Second, len(dst), off, stallRolePrimary)
		return fuse.ReadResultData(dst), 0
	}
	const n = 1 << 20
	result, errno := h.Read(t.Context(), make([]byte, n), 128<<20)
	if errno != 0 || result == nil || result.Size() != n {
		t.Fatalf("read returned %v, %v", result, errno)
	}
	result.Done()
	current := mustSession(t, s.path)
	if current.resumedFrom != s.id || current.bytesRead.Load() != n || current.deliverySnapshot().FetchBytes != n ||
		current.unconfirmedSwarm.Load() != n || current.stallCount.Load() != 1 || current.stalledNS.Load() != int64(2*time.Second) {
		t.Errorf("missing resumed credit: from=%d bytes=%d delivery=%d budget=%d stalls=%d", current.resumedFrom,
			current.bytesRead.Load(), current.deliverySnapshot().FetchBytes, current.unconfirmedSwarm.Load(), current.stallCount.Load())
	}
}

func TestPlayOutcomeConfirmationDuringPublication(t *testing.T) {
	for _, method := range []string{"open", "resume"} {
		t.Run(method, func(t *testing.T) {
			playEnv(t, false)
			ps := &PlaybackState{Path: playPath, Hash: rHash}
			app.playbackRegistry.Store(playPath, ps)
			if method == "resume" {
				playStarted(t).closeSession()
			}
			before := playCounts(t)
			// Confirm while the new session is being initialized, before it
			// is visible to the webhook. No later webhook repairs the flag.
			now := ttffNow
			ttffNow = func() time.Time {
				ttffNow = now
				if _, exists := sessions.Load(playPath); exists || !ps.confirmWebhook(time.Now(), true, false) {
					t.Fatal("confirmation did not precede publication")
				}
				return now()
			}
			if method == "open" {
				ttffRegister(playPath, 1<<30, rHash, 1, false, false)
			} else {
				sessionForRead(playPath)
			}
			s := mustSession(t, playPath)
			if !ps.GetStatus() || !s.confirmed.Load() {
				t.Error("session missed confirmation during publication")
			}
			ttffReadFailed(t.Context(), playPath)
			ps.stopWebhook(playPath)
			s.closeSession()
			before.check(t, outcomeCounts{failedStart: 1, failedReads: 1})
		})
	}
}

// A reader can stay on demand fetches throughout playback without ever
// taking a pump slot or contributing to the pump's open count.
func TestPlayOutcomeSlotlessHandles(t *testing.T) {
	for _, end := range []string{"resume and stop", "last release", "unresolved last release", "release during close", "zero byte release"} {
		t.Run(end, func(t *testing.T) {
			newTestApp(t)
			useTestGlobals(t)
			lines, advance := playEnv(t, true)
			t.Cleanup(func() { stopTimer(&app.priorityTimers, playPath) })
			s := playStarted(t)
			s.confirmed.Store(true)
			first := &MkvHandle{path: playPath, hash: s.hash, openHash: s.hash, size: s.size}
			last := &MkvHandle{path: playPath, hash: s.hash, openHash: s.hash, size: s.size}
			if end == "unresolved last release" {
				last.hash = ""
				last.cold = newColdScan(&coldStub{hash: s.hash, path: s.path, size: s.size})
			}
			registerHandle(t, first, last)
			before := playCounts(t)
			want := outcomeCounts{served: 1}
			if end == "zero byte release" {
				ttffReadFailed(t.Context(), playPath)
				want = outcomeCounts{failedStart: 1, failedReads: 1}
				first.Release(t.Context())
				before.check(t, outcomeCounts{})
				if sessionForRead(playPath) == nil {
					t.Error("sibling release lost the remaining reader's session")
				}
				last.Release(t.Context())
			} else {
				sessionActivePeers = func(string) int { return 1 }
				playRead(t, srcFetchBlock, 0, 1<<20, false, nil)
				switch end {
				case "release during close":
					first.Release(t.Context())
					entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
					native.ReachabilityOutcome = func(native.Outcome) { close(entered); <-release }
					go func() { defer close(done); s.closeSession() }()
					select {
					case <-entered: // session detached, verdict still in progress
					case <-time.After(2 * time.Second):
						close(release)
						t.Fatal("close did not reach the verdict")
					}
					last.Release(t.Context())
					before.check(t, outcomeCounts{served: 1, swarm: 1})
					close(release)
					<-done
				default:
					s.closeSession()
					before.check(t, outcomeCounts{})
					first.Release(t.Context())
					before.check(t, outcomeCounts{})
					if end == "resume and stop" {
						advance(2 * time.Minute)
						playRead(t, srcRACacheHit, 0, 1<<20, false, nil)
						stopPlay(playPath)
						mustSession(t, playPath).closeSession()
					}
					last.Release(t.Context())
				}
				want.swarm = 1
			}
			before.check(t, want)
			stopPlay(playPath)
			finishAllPlays()
			before.check(t, want)
			if end == "resume and stop" {
				got := lines()
				if len(got) != 1 {
					t.Fatalf("got %d play lines, want one", len(got))
				}
				fields := playFields(t, got[0])
				wantField(t, fields, "sessions", "2")
				wantField(t, fields, "resumed", "true")
			}
		})
	}
}

// Open asks for the caller first for readiness, then to attribute the
// reader after TTFF registration. Interleave another operation at the latter.
type openCallerContext struct {
	context.Context
	afterRegister func()
	calls         int
}

func (ctx *openCallerContext) Value(key any) any {
	v := ctx.Context.Value(key)
	if _, ok := v.(*fuse.Caller); ok {
		ctx.calls++
		if ctx.calls == 2 {
			ctx.afterRegister()
		}
	}
	return v
}

func TestPlayOutcomeProbeReleaseBeforeConfirmation(t *testing.T) {
	for _, when := range []string{"after open", "during open", "cold resolved", "cold unresolved"} {
		t.Run(when, func(t *testing.T) {
			cold := strings.HasPrefix(when, "cold")
			node, _ := useColdScan(t, cold, 2)
			playEnv(t, false)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			probe := openColdScan(t, node)
			if cold && probe.prepareColdRead(t.Context(), 0, 4096) != 0 {
				t.Fatal("cold probe did not resolve")
			}
			s := mustSession(t, probe.path)
			before := playCounts(t)
			var player *MkvHandle
			if when == "during open" {
				ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 123}),
					afterRegister: func() { _ = probe.Release(t.Context()) }}
				fh, _, errno := node.Open(ctx, 0)
				if errno != 0 {
					t.Fatalf("Open = %v", errno)
				}
				player = fh.(*MkvHandle)
				t.Cleanup(func() { _ = player.Release(context.Background()) })
				if !probe.released.Load() {
					t.Fatal("probe did not release during Open")
				}
			} else {
				player = openColdScan(t, node)
				if when == "cold resolved" && player.prepareColdRead(t.Context(), 0, 4096) != 0 {
					t.Fatal("cold player did not resolve")
				}
				_ = probe.Release(t.Context())
			}
			if got, _ := sessions.Load(s.path); got != s {
				t.Error("probe release lost the unconfirmed player's session")
			}
			raw, _ := app.playbackRegistry.Load(s.path)
			ps := raw.(*PlaybackState)
			ps.confirmWebhook(time.Now(), true, false)
			if when == "cold unresolved" && player.prepareColdRead(t.Context(), 0, 4096) != 0 {
				t.Fatal("cold player did not resolve")
			}
			ttffReadFailed(t.Context(), s.path)
			ps.stopWebhook(s.path)
			_ = player.Release(t.Context())
			if _, active := sessions.Load(s.path); active {
				t.Error("last probe release left the session active")
			}
			if _, resumable := lastClosed.Load(s.path); resumable {
				t.Error("last probe release left a resume record")
			}
			before.check(t, outcomeCounts{failedStart: 1, failedReads: 1})
		})
	}
}

func TestPlayOutcomeRemovedBeforeReplacement(t *testing.T) {
	for _, when := range []string{"idle", "open", "stopped", "pump reference", "during verdict"} {
		t.Run(when, func(t *testing.T) {
			newTestApp(t)
			useFreshReadPath(t)
			withDirCache(t)
			playEnv(t, false)
			t.Cleanup(func() { stopTimer(&app.priorityTimers, playPath) })
			s := playStarted(t)
			h := &MkvHandle{path: playPath, hash: s.hash, openHash: s.hash, size: s.size,
				ram: raCache.OpenSource(playPath, s.hash, 1, s.size)}
			registerHandle(t, h)
			old := &PlaybackState{Path: s.path, Hash: s.hash}
			app.playbackRegistry.Store(playPath, old)
			old.confirmWebhook(time.Now(), true, false)
			before := playCounts(t)
			playRead(t, srcRACacheHit, 0, 1<<20, false, nil)
			next := &PlaybackState{Path: playPath, Hash: kaHashB}
			var replacement *TTFFSession
			openReplacement := func() {
				// Regular Open registers a session before installing a playback state.
				ttffRegister(playPath, s.size, next.Hash, 2, false, false)
				replacement = mustSession(t, playPath)
				if replacement.confirmed.Load() {
					t.Error("replacement inherited the removed file's confirmation")
				}
				if _, exists := app.playbackRegistry.LoadOrStore(playPath, next); exists {
					t.Error("removed playback state still owns the path")
					app.playbackRegistry.Store(playPath, next)
				}
			}
			switch when {
			case "idle":
				s.closeSession()
				before.check(t, outcomeCounts{})
			case "stopped":
				old.stopWebhook(playPath)
				s.closeSession()
			case "pump reference":
				h.countOpen()
			case "during verdict":
				s.servedByNet.Store(true)
				native.ReachabilityOutcome = func(native.Outcome) {
					openReplacement()
					replacement.closeSession()
				}
			}
			invalidateSyncRemovedPath(playPath)
			before.check(t, outcomeCounts{served: 1})
			if when == "during verdict" {
				if got := sessionForRead(playPath); got == nil || got.resumedFrom != replacement.id {
					t.Fatal("removal discarded the replacement's resume record")
				} else {
					replacement = got
				}
			} else {
				openReplacement()
			}
			if !h.ram.Stale() {
				t.Fatal("old handle was not retired")
			}
			_ = h.Release(t.Context())
			late, cancel := context.WithCancelCause(context.WithValue(t.Context(), deliveryKey{}, &deliveryRequest{owner: s}))
			cancel(errFuseReadTimeout)
			h.noteLiveReadTimeout(late, 0, native.ErrLiveReadTimeout)
			old.confirmWebhook(time.Now(), true, false)
			if replacement.confirmed.Load() || replacement.failedReads.Load() != 0 {
				t.Error("removed source credited the replacement")
			}
			next.confirmWebhook(time.Now(), true, false)
			old.stopWebhook(playPath)
			if replacement.playStopped.Load() {
				t.Error("old stop ended the replacement")
			}
			ttffReadFailed(t.Context(), playPath)
			next.stopWebhook(playPath)
			replacement.closeSession()
			finishAllPlays()
			before.check(t, outcomeCounts{served: 1, failedStart: 1, failedReads: 1})
		})
	}
}

func TestPlayOutcomeRemovedWhileStopLogging(t *testing.T) {
	useFreshReadPath(t)
	withDirCache(t)
	playEnv(t, false)
	path, _ := playedEnv(t)
	postWebhook(t, evPayload("media.play"))
	barrier := &stopLogBarrier{logger.Handler(), make(chan struct{}), make(chan struct{})}
	logger = slog.New(barrier)
	req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(evPayload("media.stop")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handlePlexWebhook(rec, req)
	}()
	select {
	case <-barrier.reached:
	case <-done:
		t.Fatal("stop did not reach the logging barrier")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	func() {
		defer func() { close(barrier.release); <-done }()
		invalidateSyncRemovedPath(path)
		app.playbackRegistry.Store(path, &PlaybackState{Path: path, Hash: kaHashB})
		app.activePumps.Store(path, &NativePumpState{cancel: cancel})
		t.Cleanup(func() { app.activePumps.Delete(path) })
	}()
	if rec.Code != http.StatusOK || ctx.Err() != nil {
		t.Errorf("delayed stop cancelled the replacement pump, status %d, err %v", rec.Code, ctx.Err())
	}
}

func TestPlayOutcomeRemovedAfterReplacementPublished(t *testing.T) {
	newTestApp(t)
	playEnv(t, false)
	s := playStarted(t)
	old := &PlaybackState{Path: s.path, Hash: s.hash}
	app.playbackRegistry.Store(s.path, old)
	old.confirmWebhook(time.Now(), true, false)
	probe := &MkvHandle{path: s.path, openHash: s.hash}
	registerHandle(t, probe)
	before := playCounts(t)
	ttffReadFailed(t.Context(), s.path)
	s.closeSession()
	// A cold open can replace the playback entry while the old handles
	// are being closed. Its first read registers a new session.
	next := &PlaybackState{Path: s.path, Hash: kaHashB}
	app.playbackRegistry.Store(s.path, next)
	ttffRegister(s.path, s.size, next.Hash, 2, false, false)
	fresh := mustSession(t, s.path)
	next.confirmWebhook(time.Now(), true, false)
	finishRemovedPlay(s.path, old)
	before.check(t, outcomeCounts{failedStart: 1, failedReads: 1})
	if got, _ := app.playbackRegistry.Load(s.path); got != next || fresh.closed.Load() {
		t.Fatal("late invalidation ended the replacement")
	}
	// A delayed cleanup save holding the retired state must not replace
	// the new file's persisted confirmation.
	prev := stateDB
	stateDB = testStore(t, t.TempDir()+"/playback.db")
	t.Cleanup(func() { stateDB = prev })
	savePlaybackStateToDB(next)
	savePlaybackStateToDB(old)
	if row, err := stateDB.LoadPlaybackStateByPath(s.path); err != nil || row == nil || row.Hash != next.Hash {
		t.Errorf("replacement save lost: row %+v, err %v", row, err)
	}
	next.stopWebhook(s.path)
	fresh.closeSession()
	before.check(t, outcomeCounts{failedStart: 1, failedReads: 1, short: 1})
}

func TestPlayOutcomeReplacementBeforeRetirement(t *testing.T) {
	for _, order := range []string{"cold open", "regular open", "idle"} {
		t.Run(order, func(t *testing.T) {
			newTestApp(t)
			playEnv(t, false)
			s := playStarted(t)
			old := &PlaybackState{Path: s.path, Hash: s.hash}
			app.playbackRegistry.Store(s.path, old)
			old.confirmWebhook(time.Now(), true, false)
			registerHandle(t, &MkvHandle{path: s.path, openHash: s.hash})
			before := playCounts(t)
			ttffReadFailed(t.Context(), s.path)
			if order == "idle" {
				s.closeSession()
			}
			next := &PlaybackState{Path: s.path, Hash: kaHashB}
			if order != "regular open" {
				app.playbackRegistry.Store(s.path, next)
			}
			ttffRegister(s.path, s.size, next.Hash, 2, false, false)
			if order == "regular open" {
				if _, exists := app.playbackRegistry.LoadOrStore(s.path, next); exists {
					t.Error("old state still owns a different hash")
					app.playbackRegistry.Store(s.path, next)
				}
			}
			fresh := mustSession(t, s.path)
			if fresh == s || fresh.hash != next.Hash || fresh.confirmed.Load() {
				t.Error("replacement reused the removed session or its confirmation")
			}
			old.confirmWebhook(time.Now(), true, false)
			if fresh.confirmed.Load() {
				t.Error("old confirmation joined the replacement before retirement")
			}
			next.confirmWebhook(time.Now(), true, false)
			old.stopWebhook(s.path)
			if fresh.playStopped.Load() {
				t.Error("old stop ended the replacement before retirement")
			}
			playRead(t, srcRACacheHit, 0, 1<<20, false, nil)
			next.stopWebhook(s.path)
			want := outcomeCounts{failedStart: 1, failedReads: 1, served: 1}
			before.check(t, want)
			finishRemovedPlay(s.path, old)
			s.closeSession()
			fresh.closeSession()
			finishAllPlays()
			before.check(t, want)
		})
	}
}

func TestPlayRemovedStatePersistence(t *testing.T) {
	for _, order := range []string{"healthy", "in flight", "replacement saved"} {
		t.Run(order, func(t *testing.T) {
			newTestApp(t)
			useFreshReadPath(t)
			withDirCache(t)
			playEnv(t, false)
			prev := stateDB
			db := testStore(t, t.TempDir()+"/playback.db")
			stateDB = db
			t.Cleanup(func() { stateDB = prev })
			s := playStarted(t)
			old := &PlaybackState{Path: s.path, Hash: s.hash, OpenedAt: time.Now()}
			app.playbackRegistry.Store(s.path, old)
			old.confirmWebhook(time.Now(), true, false)
			savePlaybackStateToDB(old)
			if row, err := db.LoadPlaybackStateByPath(s.path); err != nil || row == nil || !row.IsHealthy {
				t.Fatalf("healthy save = %+v, %v", row, err)
			}
			switch order {
			case "in flight":
				// Stop a save after snapshotting the old state, before SQL.
				conn, err := db.SQL().Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				waiting := db.SQL().Stats().WaitCount
				saved, removed := make(chan struct{}), make(chan struct{})
				go func() { defer close(saved); savePlaybackStateToDB(old) }()
				func() {
					defer func() { _ = conn.Close(); <-saved }()
					waitUntil(t, "save queued at SQLite", func() bool { return db.SQL().Stats().WaitCount > waiting })
					go func() { defer close(removed); invalidateSyncRemovedPath(s.path) }()
					waitUntil(t, "old state to retire", old.removed.Load)
				}()
				<-removed
			case "replacement saved":
				next := &PlaybackState{Path: s.path, Hash: kaHashB, OpenedAt: time.Now(), LastSeekOff: 64 * mb, IsStopped: true}
				app.playbackRegistry.Store(s.path, next)
				savePlaybackStateToDB(next)
				finishRemovedPlay(s.path, old)
				row, err := db.LoadPlaybackStateByPath(s.path)
				if err != nil || row == nil || row.Hash != next.Hash || row.LastSeekOff != next.LastSeekOff {
					t.Fatalf("replacement save lost: %+v, %v", row, err)
				}
				return
			default:
				invalidateSyncRemovedPath(s.path)
			}
			if row, err := db.LoadPlaybackStateByPath(s.path); err != nil || row != nil {
				t.Fatalf("retired playback survived removal: %+v, %v", row, err)
			}
			restorePlaybackStates(db)
			if _, restored := app.playbackRegistry.Load(s.path); restored {
				t.Error("restart restored the removed source")
			}
		})
	}
}

func TestPlayReplacementIgnoresOldPumpAnchor(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	cfg := *gc()
	cfg.PumpOnOpen = true
	globalConfig.Store(&cfg)
	prev := stateDB
	stateDB = testStore(t, t.TempDir()+"/playback.db")
	t.Cleanup(func() { stateDB = prev })
	savePlaybackStateToDB(&PlaybackState{Path: n.vMeta.Path, Hash: kaHashB, LastSeekOff: 64 * mb, IsStopped: true})
	_ = openColdScan(t, n)
	waitUntil(t, "replacement pump read", func() bool { return len(engine.readers[0].readCalls()) > 0 })
	if off := engine.readers[0].readCalls()[0].off; off != 0 {
		t.Errorf("replacement pump inherited the old hash's offset %d", off)
	}
}

func TestPlayOutcomeRetiredOpenCannotReplaceNewSession(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run("cold="+strconv.FormatBool(cold), func(t *testing.T) {
			node, _ := useColdScan(t, cold, 2)
			withDirCache(t)
			playEnv(t, false)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			path := node.vMeta.Path
			before := playCounts(t)
			var original *MkvHandle
			if cold {
				original = openColdScan(t, node)
			}
			var replacement *TTFFSession
			var owner *PlaybackState
			now := ttffNow
			ttffNow = func() time.Time {
				// A has bound its RAM source but has not published a session.
				ttffNow = now
				if cold {
					// Cold resolution holds its handle lock. Retire the source
					// directly, without waiting to force-close that handle.
					raCache.Retire(path)
				} else {
					invalidateSyncRemovedPath(path)
				}
				meta := *node.vMeta
				meta.URL = strings.Replace(meta.URL, testHash, kaHashB, 1)
				player := openColdScan(t, &VirtualMkvNode{vMeta: &meta})
				replacement = mustSession(t, path)
				raw, _ := app.playbackRegistry.Load(path)
				owner = raw.(*PlaybackState)
				if player.hash != kaHashB || owner.Hash != kaHashB || !owner.confirmWebhook(time.Now(), true, false) {
					t.Fatal("replacement did not open and confirm")
				}
				return now()
			}
			if cold {
				if errno := original.prepareColdRead(t.Context(), 0, 4096); errno != syscall.EIO || original.hash != "" {
					t.Errorf("retired cold target returned %v, hash %q", errno, original.hash)
				}
			} else if fh, _, errno := node.Open(t.Context(), 0); errno != syscall.EIO || fh != nil {
				t.Errorf("retired Open returned %v, handle present %t", errno, fh != nil)
				if fh != nil {
					_ = fh.(*MkvHandle).Release(t.Context())
				}
			}
			if got, _ := sessions.Load(path); got != replacement || replacement == nil || replacement.closed.Load() || !replacement.confirmed.Load() {
				t.Error("retired Open displaced the confirmed replacement session")
			}
			if got, _ := app.playbackRegistry.Load(path); got != owner || owner == nil || owner.superseded() {
				t.Fatal("retired Open displaced the replacement playback state")
			}
			before.check(t, outcomeCounts{})
			ttffReadFailed(t.Context(), path)
			owner.stopWebhook(path)
			before.check(t, outcomeCounts{failedStart: 1, failedReads: 1})
		})
	}
}

func TestPlayOutcomeRetiredOpenCannotPublishPlayback(t *testing.T) {
	for _, order := range []string{"before replacement state", "after stopped replacement", "after cold replacement", "retired cold open"} {
		t.Run(order, func(t *testing.T) {
			node, _ := useColdScan(t, false, 2)
			withDirCache(t)
			playEnv(t, false)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			path := node.vMeta.Path
			meta := *node.vMeta
			meta.URL = strings.Replace(meta.URL, testHash, kaHashB, 1)
			next := &VirtualMkvNode{vMeta: &meta}
			t.Cleanup(func() { stopTimer(&app.priorityTimers, path); tailFillTargets.Delete(path); forgetPathFiles(path) })
			var resume func()
			if order == "retired cold open" {
				// Open has already checked the source before entering openCold.
				source := raCache.OpenSource(path, testHash, 2, meta.Size)
				resume = func() {
					fh, _, errno := node.openCold(t.Context(), testHash, 2, source)
					if errno != syscall.EIO || fh != nil {
						t.Errorf("retired cold open returned %v", errno)
					}
					if fh != nil {
						_ = fh.(*MkvHandle).Release(t.Context())
					} else {
						source.Release()
					}
				}
			} else {
				entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 111}),
					afterRegister: func() { close(entered); <-release }}
				go func() {
					defer close(done)
					fh, _, errno := node.Open(ctx, 0)
					if errno != syscall.EIO || fh != nil {
						t.Errorf("retired open returned %v", errno)
					}
					if fh != nil {
						_ = fh.(*MkvHandle).Release(t.Context())
					}
				}()
				resume = sync.OnceFunc(func() { close(release); <-done })
				defer resume()
				select {
				case <-entered:
				case <-done:
					t.Fatal("original open did not reach caller attribution")
				}
			}
			invalidateSyncRemovedPath(path)
			if order == "after cold replacement" {
				coldRelease = func(hash string) bool { return hash == kaHashB }
			}
			ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 222}),
				afterRegister: func() {
					if order == "before replacement state" {
						resume()
					}
				}}
			fh, _, errno := next.Open(ctx, 0)
			if errno != 0 {
				t.Fatalf("replacement open = %v", errno)
			}
			player := fh.(*MkvHandle)
			defer func() { _ = player.Release(t.Context()) }()
			raw, _ := app.playbackRegistry.Load(path)
			owner := raw.(*PlaybackState)
			owner.stopWebhook(path)
			resume()
			var stub *coldStub
			if player.cold != nil {
				stub = player.cold.stub
			}
			if got, _ := app.playbackRegistry.Load(path); got != owner || owner.Hash != kaHashB || !owner.IsStopped || owner.coldStub != stub {
				t.Fatal("retired open changed replacement playback state")
			}
			if player.cold == nil {
				s := mustSession(t, path)
				owner.confirmWebhook(time.Now(), true, false)
				if !s.confirmed.Load() || s.callerPid.Load() != 222 {
					t.Fatal("replacement lost confirmation or caller attribution")
				}
			}
		})
	}
}

func TestPlayIdleSweepRechecksReopen(t *testing.T) {
	for _, order := range []string{"during publication", "after publication", "slow open"} {
		t.Run(order, func(t *testing.T) {
			node, _ := useColdScan(t, false, 2)
			_, advance := playEnv(t, false)
			cfg := *gc()
			cfg.PumpOnOpen = false
			globalConfig.Store(&cfg)
			first := openColdScan(t, node)
			s := mustSession(t, first.path)
			advance(ttffIdleClose + time.Second)
			sweep := ttffNow()
			if sweep.UnixNano()-s.lastReadAt.Load() <= int64(ttffIdleClose) {
				t.Fatal("sweep did not select the idle session")
			}
			ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 123}),
				afterRegister: func() {
					switch order {
					case "during publication":
						s.closeIdleSession(sweep.UnixNano(), ttffIdleClose)
					case "slow open":
						s.closeIdleSession(sweep.Add(ttffIdleClose+time.Second).UnixNano(), ttffIdleClose)
					}
				}}
			fh, _, errno := node.Open(ctx, 0)
			if errno != 0 {
				t.Fatalf("idle sweep rejected a valid reopen: %v", errno)
			}
			defer func() { _ = fh.(*MkvHandle).Release(t.Context()) }()
			if order == "after publication" {
				s.closeIdleSession(sweep.UnixNano(), ttffIdleClose)
			}
			if got, _ := sessions.Load(first.path); got != s || s.closed.Load() {
				t.Fatal("idle sweep detached the refreshed session")
			}
			s.closeIdleSession(sweep.Add(ttffIdleClose+time.Second).UnixNano(), ttffIdleClose)
			if !s.closed.Load() {
				t.Fatal("genuinely idle session did not close")
			}
		})
	}
}

func TestPlayConfirmationSaveCannotCreditReplacement(t *testing.T) {
	playEnv(t, false)
	path, old := playedEnv(t)
	raw, _ := app.playbackRegistry.Load(path)
	ps := raw.(*PlaybackState)
	ps.Hash = rHash
	mustSession(t, path).hash = rHash
	tailFillTargets.Store(path, tailFillTarget{hash: rHash, fileID: old.FileIdx, size: 1 << 30})
	prev := stateDB
	db := testStore(t, t.TempDir()+"/playback.db")
	stateDB = db
	t.Cleanup(func() { stateDB = prev })
	conn, err := db.SQL().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waiting := db.SQL().Stats().WaitCount
	req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(evPayload("media.play")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); handlePlexWebhook(rec, req) }()
	var fresh *TTFFSession
	next := &PlaybackState{Path: path, Hash: kaHashB, OpenedAt: time.Now()}
	key := warmup.FileKey{Hash: kaHashB, FileIdx: 2}
	func() {
		defer func() { _ = conn.Close(); <-done }()
		waitUntil(t, "confirmed webhook saving", func() bool {
			return ps.GetStatus() && db.SQL().Stats().WaitCount > waiting
		})
		app.playbackRegistry.Store(path, next)
		tailFillTargets.Store(path, tailFillTarget{hash: next.Hash, fileID: key.FileIdx, size: 1 << 30})
		ttffRegister(path, 1<<30, next.Hash, key.FileIdx, false, false)
		fresh = mustSession(t, path)
		fresh.unconfirmedSwarm.Store(4096)
		fresh.unconfirmedFill.Store(8192)
		fresh.refusedReads.Store(1)
	}()
	if rec.Code != http.StatusOK || fresh.confirmed.Load() || fresh.budgetFloor.Load() != 0 || fresh.fillFloor.Load() != 0 || fresh.confirmedAfterRefusal.Load() {
		t.Errorf("delayed confirmation reset replacement budget: status %d, floor %d, fill %d", rec.Code, fresh.budgetFloor.Load(), fresh.fillFloor.Load())
	}
	if fileStates.EverPlayed(key) {
		t.Error("delayed confirmation marked the replacement played")
	}
}

func TestPlayRemovalWhileFirstOpenPublishes(t *testing.T) {
	node, _ := useColdScan(t, false, 2)
	withDirCache(t)
	playEnv(t, false)
	cfg := *gc()
	cfg.PumpOnOpen = false
	globalConfig.Store(&cfg)
	path := node.vMeta.Path
	t.Cleanup(func() { stopTimer(&app.priorityTimers, path); tailFillTargets.Delete(path); forgetPathFiles(path) })
	gate, done := make(chan struct{}), make(chan struct{})
	ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 123}),
		afterRegister: func() {
			// Hold removal in early-start cancellation, before retiring RAM.
			e := &app.earlyPlex
			start := time.Now()
			e.mu.Lock()
			e.pending = map[string]*earlyPlexStart{path: {done: gate, received: start}}
			e.mu.Unlock()
			go func() { defer close(done); invalidateSyncRemovedPath(path) }()
			waitUntil(t, "invalidation cancelling handoffs", func() bool {
				e.mu.Lock()
				defer e.mu.Unlock()
				if e.barrier.Before(start) {
					return false
				}
				delete(e.pending, path)
				return true
			})
		}}
	fh, _, errno := node.Open(ctx, 0)
	close(gate)
	<-done
	if errno != 0 {
		t.Fatalf("first open = %v", errno)
	}
	h := fh.(*MkvHandle)
	defer func() { _ = h.Release(t.Context()) }()
	if !h.ram.Stale() {
		t.Fatal("removal did not retire the handle")
	}
	if _, ok := app.playbackRegistry.Load(path); ok {
		t.Error("removed first open left a playback owner")
	}
	if _, ok := sessions.Load(path); ok {
		t.Error("removed first open left an active session")
	}
}

func TestPlayTimingFailedRefill(t *testing.T) {
	_, advance := playEnv(t, true)
	s := playStarted(t)
	s.confirmed.Store(true)
	advance(2 * time.Second)
	playRead(t, srcFetchBlock, 80<<20, 1<<20, true, nil)
	advance(time.Second)
	playRead(t, srcWarmupHead, 0, 1<<20, false, nil)
	playRead(t, srcRACacheHit, s.size-1<<20, 1<<20, false, nil)
	advance(time.Second)
	playRead(t, srcRACacheHit, 80<<20, 1<<20, false, nil)
	var a playSummary
	a.merge(s)
	got := a.failureTiming()
	if a.failures != 1 || got == nil || got.FirstMS != 2000 || got.LastMS != 2000 || got.Phase != "early" ||
		got.RecoveryMS == nil || *got.RecoveryMS != 2000 {
		t.Fatalf("bad failure attribution, failures=%d timing=%+v", a.failures, got)
	}
}

func TestPlayTimingLateEvidence(t *testing.T) {
	_, advance := playEnv(t, true)
	s := playStarted(t)
	s.confirmed.Store(true)
	d := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
	ctx := context.WithValue(t.Context(), deliveryKey{}, d)
	advance(time.Second)
	d.playResultOrder()
	d.finishFailure(true)
	advance(2 * time.Second)
	playRead(t, srcFetchBlock, 80<<20, 1<<20, false, nil)
	advance(time.Second)
	s.notePlayFailure(ctx)
	var a playSummary
	a.merge(s)
	got := a.failureTiming()
	if a.outcome() != playServed || got == nil || got.FirstMS != 1000 || got.LastMS != 1000 || got.RecoveryMS == nil || *got.RecoveryMS != 2000 {
		t.Fatalf("late report changed terminal time: %+v", got)
	}
	// A second setup timeout with no corresponding failure is not evidence.
	other := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
	other.finishFailure(true)
	var ambiguous playSummary
	ambiguous.merge(s)
	if ambiguous.failures != 1 || ambiguous.failureTiming() != nil {
		t.Fatal("unmatched timeout certified timing")
	}
}

func TestPlayTimingReplayedSeek(t *testing.T) {
	useTestGlobals(t)
	_, advance := playEnv(t, true)
	s := playStarted(t)
	s.confirmed.Store(true)
	old := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
	old.finishFailure(true)
	stopPlay(playPath)
	advance(30 * time.Second)
	confirmPlay(playPath, s.hash, true)
	s.notePlayFailure(context.WithValue(t.Context(), deliveryKey{}, old))
	read := func(off int64) {
		d := &deliveryRequest{owner: s, off: off, startedAt: ttffNow().UnixNano()}
		deliveryPart{session: s, src: srcFetchBlock, n: 1 << 20}.stage(context.WithValue(t.Context(), deliveryKey{}, d))
		d.commit(1 << 20)
	}
	read(0)
	read(gc().ReadAheadBudget + 1)
	advance(time.Second)
	d := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
	s.notePlayFailure(context.WithValue(t.Context(), deliveryKey{}, d))
	d.finishFailure(false)
	var a playSummary
	a.merge(s)
	if got := a.failureTiming(); a.failures != 1 || got == nil || got.FirstMS != 1000 || got.Phase != "after_seek" {
		t.Fatalf("bad replay interval: %+v", got)
	}
}

func TestPlayTimingConcurrentReplies(t *testing.T) {
	_, advance := playEnv(t, true)
	s := playStarted(t)
	s.confirmed.Store(true)
	var workers sync.WaitGroup
	for range 32 {
		d := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
		d.playResultOrder()
		workers.Go(func() { d.finishFailure(true) })
		workers.Go(func() { s.notePlayFailure(context.WithValue(t.Context(), deliveryKey{}, d)) })
	}
	workers.Wait()
	advance(time.Second)
	for range 16 {
		workers.Go(func() {
			d := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
			deliveryPart{session: s, src: srcFetchBlock, n: 64 << 10}.stage(context.WithValue(t.Context(), deliveryKey{}, d))
			d.commit(64 << 10)
		})
	}
	workers.Wait()
	var a playSummary
	a.merge(s)
	got := a.failureTiming()
	if a.failures != 32 || got == nil || got.FirstMS != 0 || got.LastMS != 0 || got.RecoveryMS == nil || *got.RecoveryMS != 1000 {
		t.Fatalf("concurrent final replies lost timing: %+v", got)
	}
}

func TestPlayTimingStableOriginBeforeData(t *testing.T) {
	for _, order := range []string{"reopen before failure", "reopen after failure", "backward clock"} {
		t.Run(order, func(t *testing.T) {
			_, advance := playEnv(t, true)
			register := func() { ttffRegister(playPath, 1<<30, rHash, 1, false, false) }
			register()
			s := mustSession(t, playPath)
			first := ttffNow()
			if order == "reopen after failure" {
				advance(2 * time.Second)
				playRead(t, srcFetchBlock, 0, 0, false, nil)
				advance(16 * time.Second)
			} else {
				advance(18 * time.Second)
			}
			register()
			if order == "backward clock" {
				advance(-19 * time.Second)
			} else {
				advance(2 * time.Second)
			}
			playRead(t, srcFetchBlock, 0, 0, false, nil)
			var a playSummary
			a.merge(s)
			if want := first.Add(18 * time.Second).UnixNano(); s.openedAt.Load() != want || a.openedAt != want {
				t.Fatal("additional open no longer refreshes TTFF")
			}
			got := a.failureTiming()
			switch order {
			case "reopen before failure":
				if got == nil || got.FirstMS != 20000 || got.LastMS != 20000 || got.Phase != "unknown" {
					t.Fatalf("failure relative to second open: %+v", got)
				}
			case "reopen after failure":
				if got == nil || got.FirstMS != 2000 || got.LastMS != 20000 || got.Phase != "early" {
					t.Fatalf("first failure displaced: %+v", got)
				}
			default:
				if got != nil {
					t.Fatalf("accepted failure before initial open: %+v", got)
				}
			}
		})
	}
}

func TestPlayTimingStableReplayOrigin(t *testing.T) {
	_, advance := playEnv(t, true)
	register := func() { ttffRegister(playPath, 1<<30, rHash, 1, false, false) }
	register()
	s := mustSession(t, playPath)
	stopPlay(playPath)
	advance(30 * time.Second)
	confirmPlay(playPath, s.hash, true)
	advance(3 * time.Second)
	register()
	advance(time.Second)
	d := &deliveryRequest{owner: s, startedAt: ttffNow().UnixNano()}
	s.notePlayFailure(context.WithValue(t.Context(), deliveryKey{}, d))
	d.finishFailure(false)
	var a playSummary
	a.merge(s)
	if got := a.failureTiming(); got == nil || got.FirstMS != 4000 || got.Phase != "early" {
		t.Fatalf("wrong replay origin: %+v", got)
	}
}
