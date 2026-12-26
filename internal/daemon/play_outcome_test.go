package daemon

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/warmup"
	"github.com/hanwen/go-fuse/v2/fuse"
)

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
			confirmPlay(playPath, true)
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
	confirmPlay(playPath, true)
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
	func() {
		defer func() { close(barrier.release); <-done }()
		postWebhook(t, evPayload("media.play"))
		ttffReadFailed(t.Context(), path)
	}()
	if rec.Code != http.StatusOK || s.playStopped.Load() {
		t.Errorf("delayed stop ended replay, status %d, stopped %v", rec.Code, s.playStopped.Load())
	}
	postWebhook(t, evPayload("media.stop"))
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
